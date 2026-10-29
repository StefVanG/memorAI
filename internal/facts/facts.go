// Package facts stores versioned values (facts) in the data home,
// tracks where each value is written (where-used patterns), and finds
// copies that drifted from the current value.
package facts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/StefVanG/memorai/internal/repos"
	"github.com/StefVanG/memorai/internal/secrets"
	"github.com/StefVanG/memorai/internal/store"
)

// Use says where a fact's value is written: file Path inside tracked
// repo Repo (its root-commit ID), matched by Pattern. Pattern is a Go
// regexp with exactly one named group, "v"; the value at a match is
// that group.
type Use struct {
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	Pattern string `json:"pattern"`
}

// Past is one superseded value of a fact.
type Past struct {
	Value     string `json:"value"`
	ValidFrom string `json:"valid_from"`
	ValidTo   string `json:"valid_to"`
}

// Fact is one versioned value. Origin records how memorAI learned it:
// stated, file or inferred.
type Fact struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Value     string `json:"value"`
	Owner     string `json:"owner"`
	Origin    string `json:"origin"`
	ValidFrom string `json:"valid_from"`
	Evidence  string `json:"evidence"`
	History   []Past `json:"history"`
	WhereUsed []Use  `json:"where_used"`
}

// Copy is one place where a fact's value is written, as found on disk.
// Start and End are the byte offsets of the value (group v) within the
// line's text; Line is 1-based.
type Copy struct {
	Use   Use    `json:"use"`
	File  string `json:"file"`
	Line  int    `json:"line"`
	Value string `json:"value"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

var origins = map[string]bool{
	"stated":   true,
	"file":     true,
	"inferred": true,
}

func validateID(id string) error {
	if !idRe.MatchString(id) {
		return fmt.Errorf("memorai: invalid fact id %q", id)
	}
	return nil
}

// Get reads facts/<id>.json from the data home.
func Get(home, id string) (Fact, error) {
	var f Fact
	if err := validateID(id); err != nil {
		return f, err
	}
	data, err := os.ReadFile(filepath.Join(home, "facts", id+".json"))
	if err != nil {
		return f, fmt.Errorf("memorai: read fact %s: %w", id, err)
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("memorai: parse fact %s: %w", id, err)
	}
	return f, nil
}

// List reads every fact in the data home, sorted by ID. A missing
// facts directory is not an error.
func List(home string) ([]Fact, error) {
	dir := filepath.Join(home, "facts")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("memorai: read %s: %w", dir, err)
	}
	var out []Fact
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("memorai: read %s: %w", e.Name(), err)
		}
		var f Fact
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, fmt.Errorf("memorai: parse %s: %w", e.Name(), err)
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Set stores f as facts/<id>.json and commits the data home as
// "fact: <id> = <value>". It validates the ID and origin, refuses
// values that match a secret pattern, and carries the existing fact's
// where-used list and history forward: when the value changes, the old
// value is appended to History with ValidTo = now. The old fact (zero
// value for a new fact) is returned. It is SetHeld under the home lock.
func Set(home string, f Fact, now time.Time) (old Fact, err error) {
	unlock, err := store.Lock(home)
	if err != nil {
		return old, err
	}
	defer unlock()
	return SetHeld(home, f, now)
}

// SetHeld stores f exactly like Set, but without taking the home lock:
// the caller must already hold store.Lock. It exists so a caller that
// commits the fact together with other home changes (e.g. removing the
// proposal file) can do it under one lock: flock is per open file, so
// taking the lock a second time from the same process would deadlock.
func SetHeld(home string, f Fact, now time.Time) (old Fact, err error) {
	if err := validateID(f.ID); err != nil {
		return old, err
	}
	if !origins[f.Origin] {
		return old, fmt.Errorf("memorai: invalid origin %q for fact %s", f.Origin, f.ID)
	}
	// Every string field is checked, not only the value: the fact
	// JSON is agent-facing storage, and a hand-crafted kind, owner
	// or evidence could carry a credential past the Set boundary.
	for field, s := range map[string]string{
		"value":    f.Value,
		"kind":     f.Kind,
		"owner":    f.Owner,
		"evidence": f.Evidence,
	} {
		if secrets.Contains(s) {
			return old, fmt.Errorf("memorai: %s for fact %s matches a secret pattern", field, f.ID)
		}
	}

	path := filepath.Join(home, "facts", f.ID+".json")
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &old); err != nil {
			return old, fmt.Errorf("memorai: parse fact %s: %w", f.ID, err)
		}
	} else if !os.IsNotExist(err) {
		return old, err
	}

	nowStr := now.UTC().Format(time.RFC3339)
	f.History = append([]Past(nil), old.History...)
	f.WhereUsed = mergeUses(old.WhereUsed, f.WhereUsed)
	if old.Value != "" && old.Value != f.Value {
		f.History = append(f.History, Past{Value: old.Value, ValidFrom: old.ValidFrom, ValidTo: nowStr})
	}
	if f.ValidFrom == "" {
		if old.ValidFrom != "" {
			f.ValidFrom = old.ValidFrom
		} else {
			f.ValidFrom = nowStr
		}
	}
	if err := store.WriteJSON(path, f); err != nil {
		return old, err
	}
	return old, store.Commit(home, fmt.Sprintf("fact: %s = %s", f.ID, f.Value), path)
}

// AddUse appends u to the fact's where-used list and commits the data
// home. The path must be a relative path inside the repo, because later
// commands write to it; the pattern must compile and have exactly one
// named group, "v". Adding a use that is already present is a no-op.
func AddUse(home, id string, u Use) error {
	if err := validateID(id); err != nil {
		return err
	}
	if err := validateUsePath(u.Path); err != nil {
		return err
	}
	if _, err := validatePattern(u.Pattern); err != nil {
		return err
	}
	unlock, err := store.Lock(home)
	if err != nil {
		return err
	}
	defer unlock()

	path := filepath.Join(home, "facts", id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("memorai: read fact %s: %w", id, err)
	}
	var f Fact
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("memorai: parse fact %s: %w", id, err)
	}
	for _, existing := range f.WhereUsed {
		if existing.Repo == u.Repo && existing.Path == u.Path && existing.Pattern == u.Pattern {
			return nil
		}
	}
	f.WhereUsed = append(f.WhereUsed, u)
	if err := store.WriteJSON(path, f); err != nil {
		return err
	}
	return store.Commit(home, fmt.Sprintf("fact: %s where-used: %s", id, u.Path), path)
}

// validateUsePath reports an error when p is not a relative path that
// stays inside its repo: it is empty, absolute, or escapes the root via
// "..". Later commands write to these paths, so an escaping path would
// write outside the repo.
func validateUsePath(p string) error {
	if !filepath.IsLocal(p) {
		return fmt.Errorf("memorai: where-used path %q must be a relative path inside its repo", p)
	}
	return nil
}

// validatePattern compiles p and requires exactly one named group, "v".
func validatePattern(p string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(p)
	if err != nil {
		return nil, fmt.Errorf("memorai: pattern: %w", err)
	}
	// SubexpNames is indexed by capture group; entry 0 is the whole
	// match and is always "".
	named := 0
	for _, name := range re.SubexpNames()[1:] {
		if name != "" {
			named++
			if name != "v" {
				return nil, fmt.Errorf("memorai: pattern must name its value group \"v\", got %q", name)
			}
		}
	}
	if named != 1 {
		return nil, fmt.Errorf("memorai: pattern must have exactly one named group \"v\"")
	}
	return re, nil
}

// mergeUses keeps the fact's existing uses and appends the ones from
// fresh that are not already present (same repo, path and pattern).
func mergeUses(old, fresh []Use) []Use {
	out := append([]Use(nil), old...)
	for _, u := range fresh {
		present := false
		for _, o := range out {
			if o.Repo == u.Repo && o.Path == u.Path && o.Pattern == u.Pattern {
				present = true
				break
			}
		}
		if !present {
			out = append(out, u)
		}
	}
	return out
}

// Copies finds every match of every where-used pattern of f on disk.
// Repo paths come from repos.Load. A use whose pattern matches
// nothing is reported as a "pattern lost" error (the surrounding text
// changed); an untracked repo, an unreadable file and a use whose path
// is not a relative path inside its repo are reported too (the JSON
// can be edited by hand).
func Copies(home string, f Fact) ([]Copy, []error) {
	rs, err := repos.Load(home)
	if err != nil {
		return nil, []error{err}
	}
	var out []Copy
	var errs []error
	for _, u := range f.WhereUsed {
		if err := validateUsePath(u.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		re, ok := rs[u.Repo]
		if !ok {
			errs = append(errs, fmt.Errorf("memorai: pattern lost: repo %s is not tracked", u.Repo))
			continue
		}
		pat, err := validatePattern(u.Pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		file := filepath.Join(re.Path, u.Path)
		data, err := os.ReadFile(file)
		if err != nil {
			errs = append(errs, fmt.Errorf("memorai: read %s: %w", u.Path, err))
			continue
		}
		v := pat.SubexpIndex("v")
		matches := 0
		for i, line := range strings.Split(string(data), "\n") {
			for _, idx := range pat.FindAllStringSubmatchIndex(line, -1) {
				if idx[2*v] < 0 {
					continue // group did not participate in this match
				}
				out = append(out, Copy{
					Use:   u,
					File:  file,
					Line:  i + 1,
					Value: line[idx[2*v]:idx[2*v+1]],
					Start: idx[2*v],
					End:   idx[2*v+1],
				})
				matches++
			}
		}
		if matches == 0 {
			errs = append(errs, fmt.Errorf("memorai: pattern lost: %s:%s: %q", u.Repo, u.Path, u.Pattern))
		}
	}
	return out, errs
}

// Drift returns every copy whose value differs from its fact's current
// value, across all facts in the data home.
func Drift(home string) ([]Copy, []error) {
	facts, err := List(home)
	if err != nil {
		return nil, []error{err}
	}
	var out []Copy
	var errs []error
	for _, f := range facts {
		copies, uerrs := Copies(home, f)
		errs = append(errs, uerrs...)
		for _, c := range copies {
			if c.Value != f.Value {
				out = append(out, c)
			}
		}
	}
	return out, errs
}
