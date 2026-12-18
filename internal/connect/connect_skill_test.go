// Package connect_test: the memorai skill as a connect action — the
// plan installs, updates or refuses it, the apply writes it as a
// whole file with a backup, the undo removes it or restores the
// older memorAI text from the connect's own backup, and a config-dir
// override moves it with the rest of the tool's connection.
package connect_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/StefVanG/memorai/internal/connect"
	"github.com/StefVanG/memorai/internal/skill"
)

// olderSkill is a SKILL.md that carries the marker but not the
// current text: the fixture for the upgrade path.
func olderSkill(t *testing.T) string {
	t.Helper()
	older := strings.Replace(string(skill.Text()), "memorai_brief", "memorai_brief_older", 1)
	if older == string(skill.Text()) || !skill.Owned([]byte(older)) {
		t.Fatalf("the older fixture is not a memorAI skill differing from the current text")
	}
	return older
}

// TestPlanInstallsSkill: on a fresh user home, each tool's plan
// carries the skill install: a whole-file action, one per tool, at
// the tool's own <config dir>/skills/memorai/SKILL.md.
func TestPlanInstallsSkill(t *testing.T) {
	for _, tc := range []struct {
		id  string
		dir string
	}{
		{id: "claude-code", dir: ".claude"},
		{id: "codex", dir: ".codex"},
		{id: "qwen-code", dir: ".qwen"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			f := newTestEnv(t)
			tool := toolWithID(t, tc.id)
			acts, err := connect.Plan(f.env(), tool)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			want := filepath.Join(f.home, tc.dir, "skills", "memorai", "SKILL.md")
			var found *connect.Action
			for i := range acts {
				if acts[i].Skill {
					if found != nil {
						t.Fatalf("the plan carries more than one skill action: %#v", acts)
					}
					found = &acts[i]
				}
			}
			if found == nil {
				t.Fatalf("the plan carries no skill action: %#v", acts)
			}
			if found.File != want {
				t.Errorf("the skill action file = %q, want %q", found.File, want)
			}
			if found.Tool != tc.id {
				t.Errorf("the skill action tool = %q, want %q", found.Tool, tc.id)
			}
			if found.Describe != "install the memorai skill: "+want {
				t.Errorf("the skill action describe = %q, want the install line for %s", found.Describe, want)
			}
		})
	}
}

// TestApplyWritesSkillAndUndoRemovesIt: the apply writes the skill
// text with mode 0644 under skills/memorai; the undo removes the
// SKILL.md and the then-empty memorai folder, and keeps the skills
// folder.
func TestApplyWritesSkillAndUndoRemovesIt(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	got := mustRead(t, skillFile)
	if !bytes.Equal(got, skill.Text()) {
		t.Errorf("the installed skill differs from skill.Text():\n--- got ---\n%s\n--- want ---\n%s", got, skill.Text())
	}
	fi, err := os.Stat(skillFile)
	if err != nil {
		t.Fatalf("stat the skill: %v", err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Errorf("the skill mode = %o, want 644", fi.Mode().Perm())
	}
	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if _, err := os.Stat(skillFile); !os.IsNotExist(err) {
		t.Errorf("the SKILL.md survived the undo: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(skillFile)); !os.IsNotExist(err) {
		t.Errorf("the empty skills/memorai folder survived the undo: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(skillFile))); err != nil {
		t.Errorf("the skills folder was removed, want it kept: %v", err)
	}
}

// TestUndoKeepsOtherFilesInSkillFolder (review focus 1): a file the
// user put next to SKILL.md survives the undo — the undo removes only
// the SKILL.md, and the folder only when it is empty.
func TestUndoKeepsOtherFilesInSkillFolder(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	dir := filepath.Join(f.home, ".claude", "skills", "memorai")
	notes := filepath.Join(dir, "notes.md")
	mustSeed(t, notes, "my own notes\n")

	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if _, err := os.Stat(notes); err != nil {
		t.Errorf("the user's notes.md did not survive the undo: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the skill folder holding the user's file was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("the SKILL.md survived the undo: %v", err)
	}
}

// TestPlanRefusesForeignSkill: a SKILL.md memorAI did not write (no
// marker) refuses the plan for the tool — the error names the
// refusal, and the file stays byte-identical.
func TestPlanRefusesForeignSkill(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	original := "---\nname: memorai\ndescription: \"my own skill\"\n---\nmy own body\n"
	mustSeed(t, skillFile, original)

	_, err := connect.Plan(f.env(), cc)
	if err == nil {
		t.Fatal("Plan succeeded, want the foreign skill refused")
	}
	if !strings.Contains(err.Error(), "a skill memorAI did not write") {
		t.Errorf("the error does not say why: %v", err)
	}
	got := mustRead(t, skillFile)
	if !bytes.Equal(got, []byte(original)) {
		t.Errorf("the foreign skill was changed:\n%s", got)
	}
}

// TestPlanSkipsCurrentSkill: after the apply, the installed skill is
// current, so the second plan carries no skill action — it is empty,
// so a repeat connect does nothing.
func TestPlanSkipsCurrentSkill(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("first Plan: %v", err)
	}
	if err := connect.Apply(f.env(), acts, time.Now()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	again, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	for _, a := range again {
		if a.Skill {
			t.Errorf("the second plan still carries the skill: %#v", a)
		}
	}
	if len(again) != 0 {
		t.Errorf("the second plan is not empty: %#v", again)
	}
}

// TestUpgradeAndUndoRestoresOlderSkill: a SKILL.md that carries the
// marker but not the current text is planned as an update; the apply
// writes the current text and records replaced_skill in the
// manifest; the undo restores the older bytes.
func TestUpgradeAndUndoRestoresOlderSkill(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	older := olderSkill(t)
	mustSeed(t, skillFile, older)

	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var found *connect.Action
	for i := range acts {
		if acts[i].Skill {
			found = &acts[i]
		}
	}
	if found == nil {
		t.Fatalf("the plan carries no skill action: %#v", acts)
	}
	if want := "update the memorai skill: " + skillFile; found.Describe != want {
		t.Errorf("the skill describe = %q, want %q", found.Describe, want)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := mustRead(t, skillFile); !bytes.Equal(got, skill.Text()) {
		t.Errorf("the upgrade did not write the current text:\n%s", got)
	}
	m := readManifest(t, f, "claude-code")
	sawSkill := false
	for _, a := range m.Actions {
		if a.File == skillFile {
			sawSkill = true
			if !a.ReplacedSkill {
				t.Errorf("the manifest's skill action does not record replaced_skill: %#v", a)
			}
		}
	}
	if !sawSkill {
		t.Fatalf("the manifest carries no action for %s: %#v", skillFile, m.Actions)
	}
	if _, err := connect.Undo(f.env(), "claude-code", now); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	got := mustRead(t, skillFile)
	if !bytes.Equal(got, []byte(older)) {
		t.Errorf("Undo did not restore the older skill:\n--- got ---\n%s\n--- want ---\n%s", got, older)
	}
}

// TestUndoRefusesReplacedSkillNotInBackup: undo restores the earlier
// skill only when the connect's own backup of it carries the marker —
// a backup edited to drop it refuses the whole undo: nothing changed,
// the manifest kept for the retry.
func TestUndoRefusesReplacedSkillNotInBackup(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	mustSeed(t, skillFile, olderSkill(t))

	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	afterApply := mustRead(t, skillFile)

	// Drop the marker from the connect's own backup of the skill.
	backup := filepath.Join(backupDir(t, f, "claude-code"), "home__.claude__skills__memorai__SKILL.md")
	b := mustRead(t, backup)
	if !skill.Owned(b) {
		t.Fatalf("the connect backup does not carry the marker: %s", b)
	}
	mustSeed(t, backup, strings.Replace(string(b), skill.Marker, "", 1))

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err == nil {
		t.Fatalf("Undo succeeded, want the marker-less backup refused (lines %q)", lines)
	}
	if !strings.Contains(err.Error(), "the replaced skill for "+skillFile+" is not in its backup; not undone") {
		t.Errorf("the error is not the backup refusal: %v", err)
	}
	if got := mustRead(t, skillFile); !bytes.Equal(got, afterApply) {
		t.Errorf("Undo changed the skill file:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(backupDir(t, f, "claude-code"), "manifest.json")); err != nil {
		t.Errorf("the manifest was not kept for the retry: %v", err)
	}
}

// TestUndoLeavesUserRewrittenSkill: the user rewrote the installed
// skill without the marker; the undo leaves it exactly in place and
// says so.
func TestUndoLeavesUserRewrittenSkill(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	rewritten := "---\nname: memorai\ndescription: \"my own skill\"\n---\nmy own body\n"
	mustSeed(t, skillFile, rewritten)

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines %q)", err, lines)
	}
	found := false
	for _, l := range lines {
		if l == skillFile+": left in place (no longer memorAI's)" {
			found = true
		}
	}
	if !found {
		t.Errorf("the Undo lines lack the left-in-place line: %#v", lines)
	}
	got := mustRead(t, skillFile)
	if !bytes.Equal(got, []byte(rewritten)) {
		t.Errorf("the rewritten skill was changed:\n%s", got)
	}
}

// TestSkillFollowsConfigOverride (review focus 2): CODEX_HOME moves
// the codex skill under the override, never to ~/.codex.
func TestSkillFollowsConfigOverride(t *testing.T) {
	f := newTestEnv(t)
	override := filepath.Join(t.TempDir(), "codex")
	t.Setenv("CODEX_HOME", override)
	cd := toolWithID(t, "codex")

	acts, err := connect.Plan(f.env(), cd)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var found *connect.Action
	for i := range acts {
		if acts[i].Skill {
			found = &acts[i]
		}
	}
	if found == nil {
		t.Fatalf("the plan carries no skill action: %#v", acts)
	}
	want := filepath.Join(override, "skills", "memorai", "SKILL.md")
	if found.File != want {
		t.Errorf("the skill action file = %q, want %q", found.File, want)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("the skill was not written under the override: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.home, ".codex", "skills", "memorai", "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("the skill leaked into the default config dir: %v", err)
	}
}

// TestSkillState: the four states of the tool's skill file — missing,
// not memorAI's, outdated and installed.
func TestSkillState(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")

	state, err := connect.SkillState(f.env(), cc)
	if err != nil {
		t.Fatalf("SkillState: %v", err)
	}
	if state != "missing" {
		t.Errorf("SkillState = %q, want missing", state)
	}

	mustSeed(t, skillFile, "---\nname: memorai\ndescription: \"my own skill\"\n---\nmy own body\n")
	state, err = connect.SkillState(f.env(), cc)
	if err != nil {
		t.Fatalf("SkillState: %v", err)
	}
	if state != "not memorAI's" {
		t.Errorf("SkillState = %q, want not memorAI's", state)
	}

	mustSeed(t, skillFile, olderSkill(t))
	state, err = connect.SkillState(f.env(), cc)
	if err != nil {
		t.Fatalf("SkillState: %v", err)
	}
	if state != "outdated" {
		t.Errorf("SkillState = %q, want outdated", state)
	}

	mustSeed(t, skillFile, string(skill.Text()))
	state, err = connect.SkillState(f.env(), cc)
	if err != nil {
		t.Fatalf("SkillState: %v", err)
	}
	if state != "installed" {
		t.Errorf("SkillState = %q, want installed", state)
	}
}

// TestUndoAfterUpgradeLeavesUserRewrittenSkill: the connect upgraded
// an older memorAI skill, then the user rewrote it without the
// marker; the undo leaves the user's file in place byte for byte
// instead of restoring the older skill over it.
func TestUndoAfterUpgradeLeavesUserRewrittenSkill(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	mustSeed(t, skillFile, olderSkill(t))
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := connect.Apply(f.env(), acts, now); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	rewritten := "---\nname: memorai\ndescription: \"my own skill\"\n---\nmy own body\n"
	mustSeed(t, skillFile, rewritten)

	lines, err := connect.Undo(f.env(), "claude-code", now)
	if err != nil {
		t.Fatalf("Undo: %v (lines %q)", err, lines)
	}
	if got := mustRead(t, skillFile); !bytes.Equal(got, []byte(rewritten)) {
		t.Errorf("the undo replaced the user's skill:\n%s", got)
	}
	found := false
	for _, l := range lines {
		if l == skillFile+": left in place (no longer memorAI's)" {
			found = true
		}
	}
	if !found {
		t.Errorf("the Undo lines lack the left-in-place line: %#v", lines)
	}
}

// TestApplyRefusesForeignSkillAfterPlan: a skill memorAI did not
// write appears between the preview and the confirm; the apply
// refuses it and leaves the file untouched, as the plan would have.
func TestApplyRefusesForeignSkillAfterPlan(t *testing.T) {
	f := newTestEnv(t)
	cc := toolWithID(t, "claude-code")
	skillFile := filepath.Join(f.home, ".claude", "skills", "memorai", "SKILL.md")
	acts, err := connect.Plan(f.env(), cc)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	foreign := "---\nname: memorai\ndescription: \"someone else's\"\n---\nbody\n"
	mustSeed(t, skillFile, foreign)

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	err = connect.Apply(f.env(), acts, now)
	if err == nil {
		t.Fatalf("Apply succeeded, want the foreign skill refused")
	}
	if !strings.Contains(err.Error(), "a skill memorAI did not write") {
		t.Errorf("the error is not the foreign-skill refusal: %v", err)
	}
	if got := mustRead(t, skillFile); !bytes.Equal(got, []byte(foreign)) {
		t.Errorf("the apply changed the foreign skill:\n%s", got)
	}
}
