// Package mining's file-source tests (phase 2, task 4): the
// configured instruction files (source class S2, user-written) and
// memory files (source class S3, agent-written) are read as sources
// after the sessions — same coverage table (kind file), same mined
// path, same queue cap. The opening rules are the ingest boundary's:
// a symlink is skipped and counted, never read; a pattern that
// matches no file is recorded skipped (reason no match); a changed
// file is re-read (new lines proposed, old lines known by hash); a
// changed or removed file sends the records backed only by it back
// to review as retractions through the mined path.
package mining

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/db"
	"github.com/StefVanG/memorai/internal/recall"
	"github.com/StefVanG/memorai/internal/records"
	"github.com/StefVanG/memorai/internal/review"
	"github.com/StefVanG/memorai/internal/store"
)

// fileEnv returns a fresh user home (a temp dir) carrying the given
// files (home-relative path to content) and a fresh database. The
// config carries exactly the file lists given and no history roots:
// the tests exercise the file phase of Backfill in isolation.
func fileEnv(t *testing.T, instruction, memory []string, files map[string]string) (string, store.Config, *db.DB) {
	t.Helper()
	userHome := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(userHome, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := store.Config{
		InstructionFiles: instruction,
		MemoryFiles:      memory,
	}
	d, err := db.Open(filepath.Join(t.TempDir(), "memorai.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return userHome, cfg, d
}

// itemByText finds the open review item whose proposed record carries
// text, failing the test when it is absent or not unique.
func itemByText(t *testing.T, d *db.DB, text string) review.Item {
	t.Helper()
	for _, it := range openReviewItems(t, d) {
		if it.Record.Text == text {
			return it
		}
	}
	t.Fatalf("no open item with record text %q", text)
	return review.Item{}
}

// TestInstructionFilesCandidates: an instruction file becomes a file
// source — one coverage row under file:<rel> with the file's
// SHA-256 under the units version (u2:), units per list item and per
// paragraph of at least 20 chars joined, a candidate per unit (a
// rule or decision marker gives that kind, any other
// instruction-file unit a rule), the evidence kind home_file with
// the relative path, the file's raw fingerprint, the unit's lines
// and the joined text as quote, source class S2, scope global.
func TestInstructionFilesCandidates(t *testing.T) {
	content := "# Rules\n\n" +
		"- Always use tabs in this project.\n" +
		"- We decided to store the config in TOML.\n" +
		"- Short\n" +
		"Remember that the build must run through uv only.\n"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		".claude/CLAUDE.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 4 || rep.Proposed != 4 || rep.Parsed != 1 ||
		rep.Skipped != 0 || rep.Failed != 0 || rep.Pending != 0 {
		t.Fatalf("report = %+v, want 4 candidates, 4 proposed, 1 parsed, nothing else", rep)
	}

	rows := coverageRows(t, d)
	if len(rows) != 1 {
		t.Fatalf("coverage rows = %v, want exactly one", rows)
	}
	row, ok := rows["file:.claude/CLAUDE.md"]
	if !ok {
		t.Fatalf("coverage rows = %v, want file:.claude/CLAUDE.md", rows)
	}
	sum := sha256.Sum256([]byte(content))
	if row.Kind != "file" || row.State != "parsed" || row.Units != 4 ||
		row.Candidates != 4 || row.Digest != fileDigest(hex.EncodeToString(sum[:])) || row.Reason != "" {
		t.Errorf("row = %+v, want a parsed file row with 4 units, 4 candidates and the units-versioned digest", row)
	}

	if items := openReviewItems(t, d); len(items) != 4 {
		t.Fatalf("open items = %d, want 4", len(items))
	}
	// The rule marker on a list item: the marker is not part of the
	// statement, the quote is the line as it stands in the file.
	rule := itemByText(t, d, "Always use tabs in this project.")
	if rule.Target != "rule" || rule.Proposer != review.MinerProposer {
		t.Errorf("rule item = %+v, want a rule by the mining proposer", rule)
	}
	if !strings.HasPrefix(rule.FactKey, "mined.") {
		t.Errorf("rule key = %q, want the mined. prefix", rule.FactKey)
	}
	if ev := rule.Record.Evidence; len(ev) != 1 || ev[0].Kind != "home_file" ||
		ev[0].RelPath != ".claude/CLAUDE.md" || ev[0].LineStart != 3 ||
		ev[0].Quote != "- Always use tabs in this project." ||
		ev[0].Fingerprint != hex.EncodeToString(sum[:]) ||
		ev[0].SourceClass != "S2" || ev[0].Summary == "" {
		t.Errorf("rule evidence = %+v, want the home_file evidence with rel path, line 3 and the cleaned line", ev)
	}
	if rule.Record.SourceClass != "S2" || rule.Record.Scope != "global" {
		t.Errorf("rule record class/scope = %s/%s, want S2/global", rule.Record.SourceClass, rule.Record.Scope)
	}
	// A decision marker in an instruction file: the choice is the
	// line, the question is not invented.
	dec := itemByText(t, d, "We decided to store the config in TOML.")
	if dec.Target != "decision" || dec.Record.Question != "not recorded (mined)" {
		t.Errorf("decision item = %+v, want a decision with the unrecorded question", dec)
	}
	// A short list item is a unit too (no length floor on list
	// items); any other instruction-file unit is a rule.
	if short := itemByText(t, d, "Short"); short.Target != "rule" {
		t.Errorf("short item = %+v, want a rule", short)
	}
	para := itemByText(t, d, "Remember that the build must run through uv only.")
	if para.Target != "rule" {
		t.Errorf("paragraph item = %+v, want a rule (the must marker)", para)
	}
	// The heading and the blank line are not units: 4 units total
	// (asserted on the coverage row above).
}

// TestInstructionSymlinkSkipped (ingest boundary): a symlinked
// instruction file is skipped and counted, never read — the target's
// content produces no candidate, no drop and no proposal.
func TestInstructionSymlinkSkipped(t *testing.T) {
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		"real.md": "- Always use tabs everywhere and in every file.\n",
	})
	claudeDir := filepath.Join(userHome, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(userHome, "real.md"), filepath.Join(claudeDir, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Skipped != 1 || rep.Candidates != 0 || rep.Proposed != 0 ||
		rep.DroppedCertain != 0 || rep.DroppedUncertain != 0 {
		t.Fatalf("report = %+v, want 1 skipped, nothing mined, nothing dropped", rep)
	}
	if n := rep.TurnSkips["symlink"]; n != 1 {
		t.Errorf("TurnSkips[symlink] = %d, want 1", n)
	}
	rows := coverageRows(t, d)
	if row, ok := rows["file:.claude/CLAUDE.md"]; !ok || row.State != "skipped" || row.Reason != "symlink" || row.Digest != "" {
		t.Errorf("row = %+v (present: %v), want skipped with reason symlink and no digest", row, ok)
	}
	if items := openReviewItems(t, d); len(items) != 0 {
		t.Errorf("open items = %d, want 0 (the symlink was never read)", len(items))
	}
}

// TestInstructionCodeFenceAndSnippetSkipped: a marker inside a fenced
// code block and memorAI's own startup snippet (the recall preamble)
// are skipped and counted — neither becomes a candidate — while the
// marked lines outside the fence are mined as usual.
func TestInstructionCodeFenceAndSnippetSkipped(t *testing.T) {
	content := "- Always run the tests before pushing.\n" +
		"```\n" +
		"- Always use the legacy build script.\n" +
		"```\n" +
		recall.Preamble + "\n" +
		"- We decided to keep the flag on.\n"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		".claude/CLAUDE.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 2 || rep.Proposed != 2 {
		t.Fatalf("report = %+v, want 2 candidates, 2 proposed", rep)
	}
	if n := rep.TurnSkips["fenced_code"]; n != 3 {
		t.Errorf("TurnSkips[fenced_code] = %d, want 3 (the fence lines and the line in between)", n)
	}
	if n := rep.TurnSkips["snippet"]; n != 1 {
		t.Errorf("TurnSkips[snippet] = %d, want 1 (the recall preamble)", n)
	}
	items := openReviewItems(t, d)
	if len(items) != 2 {
		t.Fatalf("open items = %d, want 2", len(items))
	}
	for _, it := range items {
		if strings.Contains(it.Record.Text, "legacy build") ||
			strings.Contains(it.Record.Text, recall.Preamble) {
			t.Errorf("item %+v mined fenced or snippet material", it)
		}
	}
	if item := itemByText(t, d, "Always run the tests before pushing."); item.Target != "rule" {
		t.Errorf("item = %+v, want the rule outside the fence", item)
	}
	if item := itemByText(t, d, "We decided to keep the flag on."); item.Target != "decision" {
		t.Errorf("item = %+v, want the decision after the fence", item)
	}
}

// TestMiningSkipsBothPreambles: a configured instruction file
// holding either version of memorAI's own startup snippet — the
// current preamble or the old one (PreambleV1, still pasted by
// setups that predate the impact call) — is skipped as the snippet,
// not mined as a statement.
func TestMiningSkipsBothPreambles(t *testing.T) {
	for name, line := range map[string]string{
		"current": recall.Preamble,
		"old":     recall.PreambleV1,
	} {
		userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
			".claude/CLAUDE.md": "- Always run the tests before pushing.\n" + line + "\n",
		})
		rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
		if err != nil {
			t.Fatalf("Backfill (%s): %v", name, err)
		}
		if rep.Candidates != 1 || rep.TurnSkips["snippet"] != 1 {
			t.Errorf("%s: report = %+v, want 1 candidate (the marked line) and the snippet skipped", name, rep)
		}
		for _, it := range openReviewItems(t, d) {
			if strings.Contains(it.Record.Text, line) {
				t.Errorf("%s: item %+v mined the startup snippet", name, it)
			}
		}
	}
}

// TestInstructionChangedFileOnlyNewLines (review focus 3): a changed
// file is re-read in full — the kept line is already known by hash
// (a no-op), the new line is proposed, and a second run over the
// unchanged file records nothing and proposes nothing.
func TestInstructionChangedFileOnlyNewLines(t *testing.T) {
	path := ".claude/CLAUDE.md"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		path: "- Always use tabs in this project.\n- Never cache the token.\n",
	})
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Candidates != 2 || rep1.Proposed != 2 {
		t.Fatalf("run 1 report = %+v, want 2 candidates, 2 proposed", rep1)
	}

	// Change the file: keep the first line, replace the second.
	if err := os.WriteFile(filepath.Join(userHome, filepath.FromSlash(path)),
		[]byte("- Always use tabs in this project.\n- Always lint the docs too.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 2 || rep2.Proposed != 1 || rep2.Parsed != 1 {
		t.Fatalf("run 2 report = %+v, want 2 candidates re-read, 1 proposed (the new line), 1 re-parsed", rep2)
	}
	if items := openReviewItems(t, d); len(items) != 3 {
		t.Fatalf("open items after run 2 = %d, want 3 (the kept line is not re-proposed)", len(items))
	}
	// The removed line's item is still open: it was proposed and
	// never decided (a current record does not exist, so no
	// retraction applies).
	itemByText(t, d, "Never cache the token.")

	// Unchanged: nothing re-read, nothing proposed.
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Candidates != 0 || rep3.Proposed != 0 || rep3.Parsed != 0 || rep3.Skipped != 0 {
		t.Fatalf("run 3 report = %+v, want nothing re-read, nothing proposed", rep3)
	}
}

// TestMemoryFilesAreS3Notes: a memory file (source class S3) carries
// list items only — a paragraph line is not a unit — and the units
// become note candidates unless they carry a rule or decision marker;
// the evidence is S3 home_file with the file's relative path.
func TestMemoryFilesAreS3Notes(t *testing.T) {
	content := "# Notes\n\n" +
		"- Use the internal API for the proxy.\n" +
		"A long paragraph line that carries no list marker at all.\n" +
		"- Never mix the two cache layers.\n"
	userHome, cfg, d := fileEnv(t, nil, []string{"~/.qwen/memories/*.md"}, map[string]string{
		".qwen/memories/notes.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 2 || rep.Proposed != 2 || rep.Parsed != 1 {
		t.Fatalf("report = %+v, want 2 candidates, 2 proposed, 1 parsed (the paragraph is no unit)", rep)
	}

	note := itemByText(t, d, "Use the internal API for the proxy.")
	if note.Target != "note" || note.Record.SourceClass != "S3" {
		t.Errorf("note item = %+v, want a note of source class S3", note)
	}
	if ev := note.Record.Evidence; len(ev) != 1 || ev[0].Kind != "home_file" ||
		ev[0].SourceClass != "S3" || ev[0].RelPath != ".qwen/memories/notes.md" ||
		ev[0].LineStart != 3 || ev[0].Quote != "- Use the internal API for the proxy." {
		t.Errorf("note evidence = %+v, want the S3 home_file evidence at line 3", ev)
	}
	// A rule marker in a memory file still gives a rule.
	if rule := itemByText(t, d, "Never mix the two cache layers."); rule.Target != "rule" {
		t.Errorf("item = %+v, want a rule (the never marker)", rule)
	}
	rows := coverageRows(t, d)
	if row := rows["file:.qwen/memories/notes.md"]; row.State != "parsed" || row.Units != 2 {
		t.Errorf("row = %+v, want parsed with 2 units", row)
	}
}

// TestPatternWithoutMatchIsCovered: a configured pattern that matches
// no file is recorded skipped with reason no match — a missing or
// unconfigured root is visible in coverage, never silently absent.
// When the file appears, the no-match row is superseded by the file's
// own row.
func TestPatternWithoutMatchIsCovered(t *testing.T) {
	userHome, cfg, d := fileEnv(t, []string{"~/missing/NOTES.md"}, nil, nil)
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Skipped != 1 || rep1.Candidates != 0 {
		t.Fatalf("run 1 report = %+v, want 1 skipped (no match), nothing mined", rep1)
	}
	rows := coverageRows(t, d)
	row, ok := rows["file:~/missing/NOTES.md"]
	if !ok || row.State != "skipped" || row.Reason != "no match" {
		t.Fatalf("rows = %v, want the no-match row skipped with reason no match", rows)
	}
	s, err := Coverage(d, cfg)
	if err != nil {
		t.Fatalf("Coverage: %v", err)
	}
	if s.Reasons["no match"] != 1 || s.ByKind["file"] != 1 {
		t.Errorf("summary reasons = %v, by kind = %v, want no match 1, file 1", s.Reasons, s.ByKind)
	}
	if !s.Complete {
		t.Errorf("coverage Complete = false, want true (a no-match pattern is recorded, not a hole): %v", s.Why)
	}

	// The file appears: it is mined, and the no-match row goes.
	if err := os.MkdirAll(filepath.Join(userHome, "missing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userHome, "missing", "NOTES.md"),
		[]byte("- Always check the manifest first.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Parsed != 1 || rep2.Proposed != 1 {
		t.Fatalf("run 2 report = %+v, want 1 parsed, 1 proposed", rep2)
	}
	rows = coverageRows(t, d)
	if len(rows) != 1 {
		t.Fatalf("rows after run 2 = %v, want exactly the file's row (the no-match row is superseded)", rows)
	}
	if row := rows["file:missing/NOTES.md"]; row.State != "parsed" || row.Candidates != 1 {
		t.Errorf("file row = %+v, want parsed with 1 candidate", row)
	}
}

// TestChangedFileRetractsBackedRule (design §4): a changed or removed
// file sends its records back to review — every current record whose
// every evidence is home_file of the file and whose quoted line is
// gone gets a retraction proposal on the mined path (proposer
// memorai-mining, deduplicated by hash). Approving it marks the
// record retracted, supersede-style with valid_to, out of the current
// view; a rejected retraction is remembered and never proposed again.
func TestChangedFileRetractsBackedRule(t *testing.T) {
	path := ".claude/CLAUDE.md"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		path: "- Always use the short cache.\n- Never deploy on Fridays.\n",
	})
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Proposed != 2 {
		t.Fatalf("run 1 report = %+v, want 2 proposed", rep1)
	}
	// Approve both: two current records, each backed only by the
	// file's home_file evidence.
	item1 := itemByText(t, d, "Always use the short cache.")
	item2 := itemByText(t, d, "Never deploy on Fridays.")
	for _, it := range []review.Item{item1, item2} {
		if err := review.Approve(d, "user", "checked the quote", it.ID, now); err != nil {
			t.Fatalf("Approve %d: %v", it.ID, err)
		}
	}
	if rec, err := records.Get(d, "rule", item1.FactKey, "global"); err != nil || rec.Text != item1.Record.Text {
		t.Fatalf("record not current after approve: %v", err)
	}

	// The file loses both lines: it is re-read, the new line is
	// proposed, and the two backed records are sent back to review.
	if err := os.WriteFile(filepath.Join(userHome, filepath.FromSlash(path)),
		[]byte("- Keep the changelog in one place.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Proposed != 3 {
		t.Fatalf("run 2 report = %+v, want 3 proposed (1 new line + 2 retractions)", rep2)
	}
	items := openReviewItems(t, d)
	if len(items) != 3 {
		t.Fatalf("open items after run 2 = %d, want 3", len(items))
	}
	// The retraction carries the same record (same key) with the
	// retracted status and the reason naming the file.
	var retr1, retr2 review.Item
	for _, it := range items {
		switch {
		case it.FactKey == item1.FactKey && it.Record.Status == "retracted":
			retr1 = it
		case it.FactKey == item2.FactKey && it.Record.Status == "retracted":
			retr2 = it
		}
	}
	if retr1.ID == 0 || retr2.ID == 0 {
		t.Fatalf("open items = %+v, want a retraction for each backed record", items)
	}
	if retr1.Proposer != review.MinerProposer || retr2.Proposer != review.MinerProposer {
		t.Errorf("retraction proposers = %q/%q, want the mining proposer", retr1.Proposer, retr2.Proposer)
	}
	wantReason := "its source line changed or was removed: .claude/CLAUDE.md"
	if retr1.Record.WhyChanged != wantReason {
		t.Errorf("retraction reason = %q, want %q", retr1.Record.WhyChanged, wantReason)
	}
	if retr1.BaseRow == 0 || retr1.Record.Text != item1.Record.Text {
		t.Errorf("retraction item = %+v, want the same record based on the current row", retr1)
	}

	// Approve one retraction: the record is retracted, supersede-
	// style with valid_to, out of the current view, kept in the store.
	if err := review.Approve(d, "user", "the line is gone", retr1.ID, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("Approve the retraction: %v", err)
	}
	if got := minedStateOf(t, d, retr1.ID); got != "approved" {
		t.Errorf("mined state of the retraction = %q, want approved", got)
	}
	if _, err := records.Get(d, "rule", item1.FactKey, "global"); err == nil {
		t.Error("records.Get still returns the retracted record, want no current row")
	}
	hist, err := records.History(d, "rule", item1.FactKey, "global")
	if err != nil || len(hist) != 1 {
		t.Fatalf("History of the retracted record = %v, %v; want the one kept row", hist, err)
	}
	if hist[0].Status != "retracted" || hist[0].ValidTo == "" {
		t.Errorf("retracted row = %+v, want status retracted with valid_to set", hist[0])
	}

	// Reject the other retraction: it is remembered and never
	// proposed again on a re-run.
	if err := review.Reject(d, "user", "the line is back in another file", retr2.ID, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("Reject the retraction: %v", err)
	}
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Proposed != 0 || rep3.Parsed != 0 {
		t.Fatalf("run 3 report = %+v, want nothing proposed (the rejected retraction is remembered)", rep3)
	}
	if items := openReviewItems(t, d); len(items) != 1 {
		t.Fatalf("open items after run 3 = %d, want 1 (only the new line's candidate)", len(items))
	}
	if n := minedCount(t, d, "rejected"); n != 1 {
		t.Errorf("rejected mined rows = %d, want 1 (the rejected retraction)", n)
	}
}

// TestRetractedMinedNotReproposed (phase 2, fixes D1): a mined
// candidate the user approved and then retracted is never proposed
// again — its hash is known, whatever the record's status: a re-run
// over the unchanged source re-reads nothing, and a forced re-read
// proposes only the new material.
func TestRetractedMinedNotReproposed(t *testing.T) {
	path := ".claude/CLAUDE.md"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		path: "- Always use tabs in this project.\n- Never cache the token.\n",
	})
	now := testNow()

	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Proposed != 2 {
		t.Fatalf("run 1 report = %+v, want 2 proposed", rep1)
	}
	it := itemByText(t, d, "Always use tabs in this project.")
	if err := review.Approve(d, "user", "checked the quote", it.ID, now); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if _, err := records.Retract(d, "user", "rule", it.FactKey, "global", "wrong for this project", now); err != nil {
		t.Fatalf("Retract: %v", err)
	}
	if _, err := records.Get(d, "rule", it.FactKey, "global"); err == nil {
		t.Fatal("the retracted record is still current")
	}

	// Unchanged source: nothing re-read, nothing proposed.
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Candidates != 0 || rep2.Proposed != 0 || rep2.Parsed != 0 {
		t.Fatalf("run 2 report = %+v, want nothing re-read, nothing proposed", rep2)
	}

	// The file grows by one line: the re-read re-extracts every unit,
	// but the retracted candidate's hash is known — only the new
	// line is proposed.
	if err := os.WriteFile(filepath.Join(userHome, filepath.FromSlash(path)),
		[]byte("- Always use tabs in this project.\n- Never cache the token.\n- Always lint the docs too.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Candidates != 3 || rep3.Proposed != 1 {
		t.Fatalf("run 3 report = %+v, want 3 candidates re-read, 1 proposed (only the new line)", rep3)
	}
	if items := openReviewItems(t, d); len(items) != 2 {
		t.Fatalf("open items after run 3 = %d, want 2 (the undecided old line and the new one)", len(items))
	}
	if _, err := records.Get(d, "rule", it.FactKey, "global"); err == nil {
		t.Fatal("the retracted record came back to the current view")
	}
}

// TestMemoryIndexPointersSkipped (fix B.2): a memory file's index
// pointer — a list item starting with a markdown link to a relative
// .md target — is the file's own index, not a statement: it is
// skipped and counted under pointer, never a note candidate. The
// file the pointer names is read on its own anyway.
func TestMemoryIndexPointersSkipped(t *testing.T) {
	content := "# Notes\n\n" +
		"- [User preference](user/prefs.md) — how the user likes the output\n" +
		"- [Old decision](decision-12.md) — the zstd choice and why\n" +
		"- A real note that is not a pointer at all.\n"
	userHome, cfg, d := fileEnv(t, nil, []string{"~/.qwen/memories/*.md"}, map[string]string{
		".qwen/memories/MEMORY.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 || rep.Parsed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed, 1 parsed (the pointers are no units)", rep)
	}
	if n := rep.TurnSkips["pointer"]; n != 2 {
		t.Errorf("TurnSkips[pointer] = %d, want 2 (the two index pointers)", n)
	}
	// The pointer text never reaches a proposal, with or without
	// its hook after the link.
	if items := openReviewItems(t, d); len(items) != 1 {
		t.Fatalf("open items = %d, want exactly the real note", len(items))
	}
	item := openReviewItems(t, d)[0]
	if item.Target != "note" || item.Record.Text != "A real note that is not a pointer at all." {
		t.Errorf("item = %+v, want the note, not a pointer", item)
	}
	if strings.Contains(item.Record.Text, "prefs.md") || strings.Contains(item.Record.Text, "decision-12.md") {
		t.Errorf("item %+v carries pointer text", item)
	}
	rows := coverageRows(t, d)
	if row := rows["file:.qwen/memories/MEMORY.md"]; row.State != "parsed" || row.Units != 1 {
		t.Errorf("row = %+v, want parsed with 1 unit (the pointers are skipped, not units)", row)
	}
}

// TestInstructionParagraphIsOneUnit (phase 2, fixes D2): a wrapped
// paragraph — the consecutive non-blank lines that are not a heading,
// a list item, a fence line or the startup snippet — is one unit:
// the lines joined with single spaces, the unit on the first line,
// the evidence's line_end on the last.
func TestInstructionParagraphIsOneUnit(t *testing.T) {
	want := "Always use tabs in this project, in every language we support, from the shell to the build scripts, no matter what the editor says by default."
	content := "# Rules\n\n" +
		"Always use tabs in this project, in every language we support,\n" +
		"from the shell to the build scripts, no matter what the\n" +
		"editor says by default.\n"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		".claude/CLAUDE.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 1 || rep.Proposed != 1 {
		t.Fatalf("report = %+v, want 1 candidate, 1 proposed (the paragraph is one unit)", rep)
	}
	item := itemByText(t, d, want)
	if ev := item.Record.Evidence; len(ev) != 1 || ev[0].LineStart != 3 ||
		ev[0].LineEnd != 5 || ev[0].Quote != want {
		t.Errorf("evidence = %+v, want one unit from line 3 to line 5 with the joined quote", ev)
	}
}

// TestListItemContinuation (phase 2, fixes D2): a list item's
// continuation lines — the following non-blank lines indented deeper
// than the marker, not themselves a list item, a heading, a fence
// line or the startup snippet — join the item into one unit; the
// next list item is a separate unit.
func TestListItemContinuation(t *testing.T) {
	want := "Always run the full test suite before merging, with the race detector enabled on every platform we ship to, including the integration suite."
	content := "- Always run the full test suite before merging, with the race\n" +
		"  detector enabled on every platform we ship to, including the\n" +
		"  integration suite.\n" +
		"- Never cache the token.\n"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		".claude/CLAUDE.md": content,
	})

	rep, err := Backfill(d, cfg, userHome, extractOpts, testNow())
	if err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	if rep.Candidates != 2 || rep.Proposed != 2 {
		t.Fatalf("report = %+v, want 2 candidates, 2 proposed (the wrapped item is one unit)", rep)
	}
	item := itemByText(t, d, want)
	if ev := item.Record.Evidence; len(ev) != 1 || ev[0].LineStart != 1 ||
		ev[0].LineEnd != 3 || ev[0].Quote != "- "+want {
		t.Errorf("evidence = %+v, want one unit from line 1 to line 3, the item as it stands in the file", ev)
	}
	next := itemByText(t, d, "Never cache the token.")
	if ev := next.Record.Evidence; len(ev) != 1 || ev[0].LineStart != 4 {
		t.Errorf("next item evidence = %+v, want its own unit on line 4", ev)
	}
}

// TestUnitsVersionRereadsFiles (phase 2, fixes D2): the file coverage
// digest carries the units version (u2: + the file's SHA-256): a row
// stored before the version — the unprefixed digest — does not
// match, so every file is re-read once, and the new prefixed digest
// then matches and the file is unchanged again. The old one-line
// hashes stay known: the re-read proposes nothing new.
func TestUnitsVersionRereadsFiles(t *testing.T) {
	path := ".claude/CLAUDE.md"
	content := "- Always use tabs in this project.\n"
	userHome, cfg, d := fileEnv(t, []string{"~/.claude/CLAUDE.md"}, nil, map[string]string{
		path: content,
	})
	now := testNow()
	rep1, err := Backfill(d, cfg, userHome, extractOpts, now)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if rep1.Proposed != 1 {
		t.Fatalf("run 1 report = %+v, want 1 proposed", rep1)
	}
	// The store still carries the digest the extractor stored before
	// the units version: the unprefixed SHA-256.
	sum := sha256.Sum256([]byte(content))
	if err := d.Write(context.Background(), func(tx *sql.Tx) ([]db.Event, error) {
		if _, err := tx.Exec(`UPDATE coverage SET digest=? WHERE source=?`,
			hex.EncodeToString(sum[:]), "file:"+path); err != nil {
			return nil, err
		}
		return []db.Event{{Actor: "test", Op: "test", Table: "coverage",
			RecordID: "file:" + path}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	rep2, err := Backfill(d, cfg, userHome, extractOpts, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if rep2.Parsed != 1 || rep2.Candidates != 1 || rep2.Proposed != 0 {
		t.Fatalf("run 2 report = %+v, want the file re-read once, nothing new proposed", rep2)
	}
	rep3, err := Backfill(d, cfg, userHome, extractOpts, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if rep3.Parsed != 0 || rep3.Candidates != 0 || rep3.Proposed != 0 {
		t.Fatalf("run 3 report = %+v, want the file unchanged under the new digest", rep3)
	}
}
