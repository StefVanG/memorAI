package picture

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/StefVanG/memorai/internal/db"
)

// ErrNotInRepo is what the picture tools return when the working
// directory is not inside a git checkout: the picture is per repo, so
// there is nothing to read or write outside one.
var ErrNotInRepo = errors.New("memorai: not in a repo: the picture is per repo")

// ErrNoCommit is what the picture tools return when the checkout has
// no commit yet: with no root commit there is no repo identity, and
// the picture is per repo, so the call fails closed instead of
// serving or writing an empty identity several sessions would share.
var ErrNoCommit = errors.New("memorai: this repo has no commit yet: the picture needs one")

// UpdateInput is the JSON shape of the picture update: the MCP tool
// argument and the CLI stdin share it, so the orchestrator's scripts
// and the agents send the same object.
type UpdateInput struct {
	Sections []SectionInput `json:"sections"`
}

// InRepo reports whether dir is inside a git checkout: a directory
// whose rev-parse --show-toplevel succeeds. Subfolders count — the
// agent's working directory may be below the repo top.
func InRepo(dir string) bool {
	_, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	return err == nil
}

// RenderPicture renders the shared picture of the checkout at dir
// (repo its identity): the map filtered to paths when given, then
// each current section whose bound files sit in paths' packages (all
// sections when paths is nil), each with its fresh/stale state
// (Check against this checkout), its provenance and its text. The
// sections are the agent's account of the code — they orient a
// reader, they are never evidence (spec §3.2, §5, §6).
func RenderPicture(d *db.DB, dir, repo string, paths []string) (string, error) {
	m, err := BuildMap(dir, paths)
	if err != nil {
		return "", err
	}
	secs, err := Current(d, repo)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if mapText := m.Render(); mapText != "" {
		b.WriteString(mapText)
		if !strings.HasSuffix(mapText, "\n") {
			b.WriteString("\n")
		}
	}
	var pkgs map[string]bool
	if len(paths) > 0 {
		pkgs = packagesFor(paths)
	}
	for _, s := range secs {
		if pkgs != nil && !sectionInPackages(s, pkgs) {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(renderSection(s, Check(dir, s)))
	}
	return b.String(), nil
}

// RenderUpdateReport formats the outcome of an Update for the agent
// or the script that called it: the sections written and retired, the
// secret spans the cleaning dropped (never kept), and one line per
// identifier warning.
func RenderUpdateReport(rep UpdateReport) string {
	lines := []string{
		fmt.Sprintf("written: %d, retired: %d", rep.Written, rep.Retired),
		fmt.Sprintf("dropped: %d certain, %d uncertain", rep.DroppedCertain, rep.DroppedUncertain),
	}
	lines = append(lines, rep.Warnings...)
	return strings.Join(lines, "\n")
}

// renderSection renders one section as served: its title, its fresh
// (or stale, naming the changed files and the commit it was written
// against) or files-gone state, its provenance flagged as the
// agent's account, and its text (spec §3.2, §5).
func renderSection(s Section, fr Freshness) string {
	var b strings.Builder
	b.WriteString("## " + s.Title + "\n")
	switch fr.State {
	case "fresh":
		b.WriteString("fresh\n")
	case "files-gone":
		b.WriteString("files gone\n")
	default: // "stale": still served, with what to re-read.
		fmt.Fprintf(&b, "stale: %s changed since %s, %s\n",
			strings.Join(fr.Changed, ", "), s.WrittenAt, s.Head)
	}
	fmt.Fprintf(&b, "written by %s on %s, agent's account\n", s.Writer, s.WrittenAt)
	b.WriteString(s.Text)
	if !strings.HasSuffix(s.Text, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// packagesFor returns the set of package directories (the directory
// of each cleaned path) that paths names: the filter the map and the
// sections share, since a file is rarely understood without its
// package.
func packagesFor(paths []string) map[string]bool {
	pkgs := make(map[string]bool, len(paths))
	for _, p := range paths {
		pkgs[filepath.Dir(filepath.Clean(p))] = true
	}
	return pkgs
}

// sectionInPackages reports whether any of the section's bound files
// sits in one of the packages: the test that keeps a filtered read to
// the sections the reader is about to work in.
func sectionInPackages(s Section, pkgs map[string]bool) bool {
	for _, f := range s.Files {
		if pkgs[filepath.Dir(f.Path)] {
			return true
		}
	}
	return false
}
