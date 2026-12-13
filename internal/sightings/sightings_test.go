// Package sightings_test drives the observation log over the
// store's database: a record overwrites the same triple in place,
// untrusted client names are not stored (and are not errors), and
// List orders by client, kind and repo.
package sightings_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/sightings"
)

func openDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// TestRecordUpserts: two records of the same triple, an hour apart,
// give List one row with the later At — the log overwrites in place,
// it does not append.
func TestRecordUpserts(t *testing.T) {
	d := openDB(t)
	first := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	for _, at := range []time.Time{first, second} {
		if err := sightings.Record(d, "claude-code", sightings.Receiving, "repo-id", at); err != nil {
			t.Fatalf("Record at %s: %v", at, err)
		}
	}
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("List returned %d rows, want 1: %#v", len(all), all)
	}
	s := all[0]
	if s.Client != "claude-code" || s.Kind != sightings.Receiving || s.Repo != "repo-id" {
		t.Fatalf("row = (%s, %s, %s), want (claude-code, receiving, repo-id)", s.Client, s.Kind, s.Repo)
	}
	if !s.At.Equal(second) {
		t.Fatalf("At = %s, want %s (the later sighting)", s.At, second)
	}
}

// TestRecordKeepsLatest: a sighting that arrives late — an older
// timestamp recorded after a newer one, as two sessions racing to the
// store can do — never moves the row back in time, including within
// the same second (a sub-second stamp against a whole second).
func TestRecordKeepsLatest(t *testing.T) {
	cases := []struct {
		name         string
		newer, older time.Time
	}{
		{"minutes", time.Date(2026, 12, 13, 10, 1, 0, 0, time.UTC), time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
		{"same second", time.Date(2026, 12, 13, 10, 0, 1, 500_000_000, time.UTC), time.Date(2026, 12, 13, 10, 0, 1, 0, time.UTC)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := openDB(t)
			for _, at := range []time.Time{c.newer, c.older} {
				if err := sightings.Record(d, "codex", sightings.Connected, "r1", at); err != nil {
					t.Fatalf("Record at %s: %v", at, err)
				}
			}
			all, err := sightings.List(d)
			if err != nil || len(all) != 1 {
				t.Fatalf("List = %#v, %v; want one row", all, err)
			}
			if !all[0].At.Equal(c.newer) {
				t.Fatalf("At = %s, want %s (the newer sighting is kept)", all[0].At, c.newer)
			}
		})
	}
}

// TestSightingRejectsUntrustedClient: a client name that looks like
// a secret, is over 64 bytes, or carries a control character is not
// stored, and Record returns nil — a sighting is an observation, not
// an error the session has to handle.
func TestSightingRejectsUntrustedClient(t *testing.T) {
	d := openDB(t)
	now := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	clients := []string{
		"sk-" + strings.Repeat("a1b2c3", 10), // a secret (openai_style_key)
		strings.Repeat("n", 65),              // 65 bytes
		"a\x07b",                             // a control character
	}
	for _, c := range clients {
		if err := sightings.Record(d, c, sightings.Receiving, "repo-id", now); err != nil {
			t.Fatalf("Record(%q) = %v, want nil (an untrusted name is dropped, not an error)", c, err)
		}
	}
	all, err := sightings.List(d)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("List returned %d rows, want none: %#v", len(all), all)
	}
}
