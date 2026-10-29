// Package rules renders the memorAI rule files into the marked
// sections of the instruction files the user configured. The section
// between the begin and end markers is generated: everything outside
// the markers is the user's own text and is preserved byte for byte.
// A file whose markers are damaged (only one of them, or one of them
// twice) is never written: the rules are reported, and a human fixes
// the file. Rules plan changes for the propagator; the propagator
// never imports this package (it would cycle), and instead looks
// fresh rule plans up through its RulePlan hook, which this package
// sets in init.
package rules

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/ledger"
	"github.com/StefVanG/memorai/internal/propagate"
	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// BeginMarker and EndMarker delimit the generated section inside an
// instruction file. They are written on their own lines, and the text
// between them is owned by memorAI; the text outside is the user's
// and stays byte-identical across upserts.
const (
	BeginMarker = "<!-- memorai:rules:begin (generated from memorAI; edit the rules there, not here) -->"
	EndMarker   = "<!-- memorai:rules:end -->"
)

// roleRe is the shape of a role directory name under rules/roles.
var roleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Body renders the rule body for role: the rules/*.md files of the
// data home sorted by file name (or rules/roles/<role>/*.md for a
// role), each with its trailing newlines stripped, joined with
// exactly one blank line between them. A missing rules directory (or
// one without .md files) renders as the empty string. role must be
// "" or match ^[a-z0-9][a-z0-9-]*$.
func Body(home, role string) (string, error) {
	if role != "" && !roleRe.MatchString(role) {
		return "", fmt.Errorf("memorai: invalid rule role %q", role)
	}
	var dir string
	if role == "" {
		dir = filepath.Join(home, "rules")
	} else {
		dir = filepath.Join(home, "rules", "roles", role)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("memorai: read rules %s: %w", dir, err)
	}
	parts := []string{}
	for _, e := range entries { // ReadDir sorts by file name
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", fmt.Errorf("memorai: read rule %s: %w", e.Name(), err)
		}
		parts = append(parts, strings.TrimRight(string(data), "\n"))
	}
	return strings.Join(parts, "\n\n"), nil
}

// Upsert returns content with the memorAI section set to body. The
// markers must sit on their own lines; the lines between them are
// replaced and every byte outside the markers is preserved, so files
// with CRLF line endings outside the section survive unchanged. With
// no markers at all, "\n" + begin + "\n" + body + "\n" + end + "\n"
// is appended. Content that carries only one marker, or a marker
// twice, is refused with an error and returned unchanged: a damaged
// section is never guessed at.
func Upsert(content, body string) (string, error) {
	lines := strings.Split(content, "\n")
	begin, end := -1, -1
	for i, line := range lines {
		switch line {
		case BeginMarker, BeginMarker + "\r":
			if begin != -1 {
				return content, fmt.Errorf("memorai: damaged markers: %q appears twice", BeginMarker)
			}
			begin = i
		case EndMarker, EndMarker + "\r":
			if end != -1 {
				return content, fmt.Errorf("memorai: damaged markers: %q appears twice", EndMarker)
			}
			end = i
		}
	}
	switch {
	case begin == -1 && end == -1:
		return content + "\n" + BeginMarker + "\n" + body + "\n" + EndMarker + "\n", nil
	case begin == -1:
		return content, fmt.Errorf("memorai: damaged markers: only %q is present", EndMarker)
	case end == -1:
		return content, fmt.Errorf("memorai: damaged markers: only %q is present", BeginMarker)
	case begin > end:
		return content, fmt.Errorf("memorai: damaged markers: %q comes after %q", BeginMarker, EndMarker)
	}
	out := make([]string, 0, len(lines)+2)
	out = append(out, lines[:begin]...)
	out = append(out, BeginMarker, body, EndMarker)
	out = append(out, lines[end+1:]...)
	return strings.Join(out, "\n"), nil
}

// Plan renders every configured rule file and returns one change per
// file whose content would change: one per GlobalRuleFiles entry
// (target live_config, repo role "global", file = absolute path, no
// repo) and one per existing RepoRuleFiles file in a tracked repo
// whose role has a rules/roles/<role>/ directory. Each change carries
// a single whole-file edit (Old = current content, New = rendered
// content); Kind is "rule", Origin "stated", Shape "new" when the
// file has no markers yet, "exact" when it does. A file with damaged
// markers produces no change and its error is joined into the
// returned error. A GlobalRuleFiles entry must be absolute or start
// with ~/ (expanded to the user's home directory); any other relative
// path is an error and is never resolved against the data home. A
// rendered body that matches a secret pattern is refused with an error
// and nothing is planned: a rule file is the one place memorAI writes
// user content verbatim into agent instructions, and a secret there
// must not be propagated.
func Plan(home string, cfg store.Config) ([]propagate.Change, error) {
	rs, err := repos.Load(home)
	if err != nil {
		return nil, err
	}
	globalBody, err := Body(home, "")
	if err != nil {
		return nil, err
	}
	if secrets.Contains(globalBody) {
		return nil, fmt.Errorf("memorai: the rules contain a secret pattern; remove it before planning")
	}
	now := time.Now().UTC()
	out := []propagate.Change{}
	var errs []error

	add := func(repo, repoPath, file, current, body, target, role string) {
		// The display name is what a human sees in errors: the repo
		// path for a repo file, the file name for a global one.
		display := file
		if repoPath == "" {
			display = filepath.Base(file)
		}
		ch, perr := ruleChange(repo, repoPath, file, current, body, target, role, display, now)
		if perr != nil {
			errs = append(errs, perr)
			return
		}
		if ch.ID != "" {
			out = append(out, ch)
		}
	}

	for _, gf := range cfg.GlobalRuleFiles {
		path, perr := resolveGlobalPath(gf)
		if perr != nil {
			errs = append(errs, perr)
			continue
		}
		current := ""
		if data, rerr := os.ReadFile(path); rerr == nil {
			current = string(data)
		} else if !os.IsNotExist(rerr) {
			errs = append(errs, rerr)
			continue
		}
		add("global", "", path, current, globalBody, "live_config", "global")
	}

	ids := make([]string, 0, len(rs))
	for id := range rs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		re := rs[id]
		// Only repos whose role has a rules directory get their rule
		// files managed; everything else is left untouched.
		if _, serr := os.Stat(filepath.Join(home, "rules", "roles", re.Role)); serr != nil {
			continue
		}
		body, berr := Body(home, re.Role)
		if berr != nil {
			errs = append(errs, berr)
			continue
		}
		if secrets.Contains(body) {
			return nil, fmt.Errorf("memorai: the rules for role %q contain a secret pattern; remove it before planning", re.Role)
		}
		for _, relPath := range cfg.RepoRuleFiles {
			full := filepath.Join(re.Path, relPath)
			data, rerr := os.ReadFile(full)
			if rerr != nil {
				if os.IsNotExist(rerr) {
					continue // only existing rule files are managed
				}
				errs = append(errs, rerr)
				continue
			}
			add(re.ID, re.Path, relPath, string(data), body,
				ledger.ClassifyTarget(re.Path, relPath, cfg.LiveConfigDirs), re.Role)
		}
	}
	return out, errors.Join(errs...)
}

// resolveGlobalPath resolves a GlobalRuleFiles entry: a leading ~/ is
// expanded to the user's home directory, an absolute path is used as
// is, and any other relative path is refused — resolving it against
// the data home would silently manage the wrong file.
func resolveGlobalPath(gf string) (string, error) {
	if strings.HasPrefix(gf, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("memorai: cannot expand %q: %v", gf, err)
		}
		return filepath.Join(home, gf[2:]), nil
	}
	if filepath.IsAbs(gf) {
		return gf, nil
	}
	return "", fmt.Errorf("memorai: global rule file %q must be an absolute path or start with ~/", gf)
}

// ruleChange renders one rule file: current + body through Upsert.
// When the rendered content equals the current content it returns an
// empty change (ID ""); a damaged section returns the error. rel is
// the file name the outcome and commit message will show.
func ruleChange(repo, repoPath, file, current, body, target, role, rel string, now time.Time) (propagate.Change, error) {
	if body == "" && !strings.Contains(current, BeginMarker) {
		// An empty body never adds a section to a file that has none
		// (an empty marked section is noise); a file that already
		// carries the section is still updated to the empty body.
		return propagate.Change{}, nil
	}
	rendered, err := Upsert(current, body)
	if err != nil {
		return propagate.Change{}, fmt.Errorf("memorai: %s: %v", rel, err)
	}
	if rendered == current {
		return propagate.Change{}, nil
	}
	shape := "new"
	if strings.Contains(current, BeginMarker) {
		shape = "exact"
	}
	return propagate.Change{
		ID:       propagate.ChangeID("rule", repo, file, rendered),
		FactID:   "rule",
		Repo:     repo,
		RepoPath: repoPath,
		File:     file,
		Edits:    []propagate.Edit{{Old: current, New: rendered}},
		Labels: ledger.Labels{
			Kind:     "rule",
			Origin:   "stated",
			Target:   target,
			Shape:    shape,
			RepoRole: role,
		},
		Created: now,
	}, nil
}

// init wires the propagator's RulePlan hook to this package's Plan.
// The propagator must not import rules: rules returns its changes as
// []propagate.Change, so the reverse import would cycle.
func init() {
	propagate.RulePlan = func(home string) ([]propagate.Change, error) {
		cfg, err := store.LoadConfig(home)
		if err != nil {
			return nil, err
		}
		return Plan(home, cfg)
	}
}
