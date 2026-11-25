// Unattended mode (phase 1, task 8, design §6): the user, from the
// CLI, decides when the configured reviewer agent may decide review
// items while the user is away. The end time is stored in the
// settings table (migration 3) as UTC RFC3339 under the key
// unattended_until, every change through one db.Write with an audit
// event (actor user), and there is no MCP surface for it.
package review

import (
	"context"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
)

// unattendedNow is the fixed clock of the unattended tests, in UTC.
var unattendedNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

// TestUnattendedSetAndRead: SetUnattended stores until (UTC RFC3339)
// and Unattended reports it — on while now is before until, off at
// and after it. The settings row carries the exact stored string.
func TestUnattendedSetAndRead(t *testing.T) {
	d := newDB(t)
	until := unattendedNow.Add(2 * time.Hour)

	if err := SetUnattended(d, until, unattendedNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	got, on, err := Unattended(d, unattendedNow)
	if err != nil {
		t.Fatalf("Unattended: %v", err)
	}
	if !on || !got.Equal(until.UTC()) {
		t.Fatalf("Unattended = %v %v, want %v on", got, on, until.UTC())
	}
	var stored string
	if err := d.SQL().QueryRow(`SELECT value FROM settings WHERE key='unattended_until'`).Scan(&stored); err != nil {
		t.Fatalf("read settings: %v", err)
	}
	if stored != until.UTC().Format(time.RFC3339) {
		t.Fatalf("stored value = %q, want %q (UTC RFC3339)", stored, until.UTC().Format(time.RFC3339))
	}
	// At and after the end time, off.
	if _, on, err := Unattended(d, until); err != nil || on {
		t.Fatalf("Unattended at the end time = %v %v, want off", on, err)
	}
	if _, on, err := Unattended(d, until.Add(time.Second)); err != nil || on {
		t.Fatalf("Unattended after the end time = %v %v, want off", on, err)
	}
}

// TestUnattendedAuditEvent: the set goes through db.Write with an
// audit event — actor user, op unattended, the old value in before
// (empty the first time) and the new one in after (design §3).
func TestUnattendedAuditEvent(t *testing.T) {
	d := newDB(t)
	until := unattendedNow.Add(time.Hour)
	if err := SetUnattended(d, until, unattendedNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	until2 := unattendedNow.Add(3 * time.Hour)
	if err := SetUnattended(d, until2, unattendedNow); err != nil {
		t.Fatalf("SetUnattended (extend): %v", err)
	}
	want1 := until.UTC().Format(time.RFC3339)
	want2 := until2.UTC().Format(time.RFC3339)
	rows, err := d.Audit(context.Background(), 10)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	// The audit is newest first: the extend (before = the first
	// value) leads, the first set (before empty) follows.
	if len(rows) != 2 {
		t.Fatalf("audit has %d rows, want exactly two", len(rows))
	}
	for _, r := range rows {
		if r.Table != "settings" || r.Op != "unattended" || r.Actor != "user" {
			t.Fatalf("event = table %q op %q actor %q, want settings / unattended / user",
				r.Table, r.Op, r.Actor)
		}
	}
	if rows[0].Before != want1 || rows[0].After != want2 {
		t.Fatalf("extend event = before %q after %q, want %q / %q",
			rows[0].Before, rows[0].After, want1, want2)
	}
	if rows[1].Before != "" || rows[1].After != want1 {
		t.Fatalf("first event = before %q after %q, want empty / %q",
			rows[1].Before, rows[1].After, want1)
	}
}

// TestSetUnattendedRefusesNotFuture: until must be after now — the
// mode cannot be switched on until a time that is already past, and
// now itself is not in the future.
func TestSetUnattendedRefusesNotFuture(t *testing.T) {
	d := newDB(t)
	for _, until := range []time.Time{
		unattendedNow.Add(-time.Minute),
		unattendedNow,
	} {
		err := SetUnattended(d, until, unattendedNow)
		if err == nil {
			t.Fatalf("SetUnattended(%v) succeeded, want the future-time refusal", until)
		}
		if want := "memorai: unattended needs a time in the future"; err.Error() != want {
			t.Fatalf("error = %q, want %q", err, want)
		}
	}
	if _, on, err := Unattended(d, unattendedNow); err != nil || on {
		t.Fatalf("Unattended = %v %v after refusals, want off", on, err)
	}
}

// TestClearUnattended: ClearUnattended deletes the key, audited with
// the old value in before, and is a no-op — no write, no event — when
// the key is absent.
func TestClearUnattended(t *testing.T) {
	d := newDB(t)
	until := unattendedNow.Add(time.Hour)
	if err := SetUnattended(d, until, unattendedNow); err != nil {
		t.Fatalf("SetUnattended: %v", err)
	}
	if err := ClearUnattended(d, unattendedNow); err != nil {
		t.Fatalf("ClearUnattended: %v", err)
	}
	if _, on, err := Unattended(d, unattendedNow); err != nil || on {
		t.Fatalf("Unattended = %v %v after clear, want off", on, err)
	}
	// The unattended key is gone (the other settings rows — like
	// the ledger's ledger_since, migration 12 — are not unattended's
	// to keep or clear).
	var n int
	if err := d.SQL().QueryRow(`SELECT COUNT(*) FROM settings WHERE key='unattended_until'`).Scan(&n); err != nil {
		t.Fatalf("count settings: %v", err)
	}
	if n != 0 {
		t.Fatalf("settings has %d rows for unattended_until, want none after clear", n)
	}
	rows, err := d.Audit(context.Background(), 10)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	var clear *db.AuditRow
	for i := range rows {
		if rows[i].Table == "settings" && rows[i].Op == "unattended_clear" {
			clear = &rows[i]
		}
	}
	if clear == nil {
		t.Fatal("the clear is not audited")
	}
	if clear.Actor != "user" || clear.Before != until.UTC().Format(time.RFC3339) || clear.After != "" {
		t.Fatalf("clear event = actor %q before %q after %q, want user / %q / empty",
			clear.Actor, clear.Before, clear.After, until.UTC().Format(time.RFC3339))
	}
	// A clear when the key is absent changes nothing: no new audit
	// row.
	before, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if err := ClearUnattended(d, unattendedNow); err != nil {
		t.Fatalf("ClearUnattended (absent): %v", err)
	}
	after, err := d.Audit(context.Background(), 100)
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("a no-op clear wrote %d audit rows, want none", len(after)-len(before))
	}
}
