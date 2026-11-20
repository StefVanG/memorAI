// Package picture provides the shared code picture: a repo map
// computed on demand from the checkout, and understanding sections
// agents write about the code.
package picture

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/StefVanG/memorai/internal/repos"
)

// Symbol is one Go symbol in a file.
type Symbol struct{ Kind, Name, Signature string }

// FileEntry is one tracked file in the repo map.
type FileEntry struct {
	Path, Package, LastCommit, LastDate string
	Size                                int64
	Symbols                             []Symbol
}

// RepoMap is the computed picture of a repository.
type RepoMap struct {
	Top   string
	Files []FileEntry
}

const (
	maxGoFileSize  = 1 << 20 // 1 MiB
	renderCap      = 400     // above this many entries, Render uses per-package summary
	renderMaxBytes = 24 << 10
)

// BuildMap computes the repo map from the checkout at dir. paths is a
// repo-relative filter (nil = whole repo); each path widens to its
// package directory.
func BuildMap(dir string, paths []string) (RepoMap, error) {
	// Resolve the repo top.
	top, err := gitOutput(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return RepoMap{}, fmt.Errorf("memorai: picture map: %w", err)
	}

	// List tracked files from the repo top: dir may be a subfolder
	// (an agent's working directory), and git prints paths relative
	// to the directory it is run in.
	out, err := gitOutput(top, "ls-files", "-z")
	if err != nil {
		return RepoMap{}, fmt.Errorf("memorai: picture map: %w", err)
	}
	allFiles := strings.Split(out, "\x00")

	// One git log pass for last commit per file. core.quotePath=false
	// keeps non-ASCII names raw, so they match ls-files -z output.
	logOut, err := gitOutput(top, "-c", "core.quotePath=false", "log", "--format=%x00%h %cs", "--name-only")
	if err != nil {
		return RepoMap{}, fmt.Errorf("memorai: picture map: %w", err)
	}
	lastCommit, lastDate := parseLog(logOut)

	// Build entries.
	var files []FileEntry
	for _, p := range allFiles {
		if p == "" {
			continue
		}
		if !matchesFilter(p, paths) {
			continue
		}
		abs := filepath.Join(top, p)
		info, err := os.Lstat(abs)
		if err != nil {
			continue
		}
		entry := FileEntry{
			Path:       p,
			Package:    filepath.Dir(p),
			LastCommit: lastCommit[p],
			LastDate:   lastDate[p],
			Size:       info.Size(),
		}
		if strings.HasSuffix(p, ".go") && info.Size() <= maxGoFileSize {
			entry.Symbols = goSymbols(top, p)
		}
		files = append(files, entry)
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return RepoMap{Top: top, Files: files}, nil
}

// Has reports whether the map contains a file at the given repo-relative path.
func (m RepoMap) Has(path string) bool {
	for _, f := range m.Files {
		if f.Path == path {
			return true
		}
	}
	return false
}

// Knows reports whether the map contains a Go symbol by name or Recv.Method.
// The receiver of Recv.Method must match the method's receiver type
// exactly (a "Count" query does not match a "Counter" method).
func (m RepoMap) Knows(ident string) bool {
	if i := strings.IndexByte(ident, '.'); i > 0 {
		recv := ident[:i]
		method := ident[i+1:]
		for _, f := range m.Files {
			for _, s := range f.Symbols {
				if s.Kind == "method" && s.Name == method && baseReceiver(s.Signature) == recv {
					return true
				}
			}
		}
		return false
	}
	for _, f := range m.Files {
		for _, s := range f.Symbols {
			if s.Name == ident {
				return true
			}
		}
	}
	return false
}

// Render produces the human-readable map, three levels:
//  1. at most renderCap files and the full output (with symbols) at
//     most renderMaxBytes: one line per file, then its symbol lines;
//  2. at most renderCap files but over renderMaxBytes: one line per
//     file with a symbol count, no symbol lines;
//  3. more than renderCap files: one line per directory.
func (m RepoMap) Render() string {
	if len(m.Files) > renderCap {
		var b strings.Builder
		renderSummary(&b, m.Files)
		return b.String()
	}
	var b strings.Builder
	for _, f := range m.Files {
		fmt.Fprintf(&b, "%s (%d bytes, %s %s)\n", f.Path, f.Size, f.LastDate, f.LastCommit)
		for _, s := range f.Symbols {
			if s.Kind == "const" || s.Kind == "var" {
				continue
			}
			fmt.Fprintf(&b, "  %s %s\n", s.Kind, s.Signature)
		}
	}
	if b.Len() <= renderMaxBytes {
		return b.String()
	}
	b.Reset()
	for _, f := range m.Files {
		fmt.Fprintf(&b, "%s (%d bytes, %s %s, %d symbols)\n", f.Path, f.Size, f.LastDate, f.LastCommit, renderedSymbolCount(f.Symbols))
	}
	return b.String()
}

// renderedSymbolCount counts the symbols Render prints and counts:
// consts and vars are indexed for Knows but never rendered, so the
// map's size stays as measured in fixes H.
func renderedSymbolCount(syms []Symbol) int {
	n := 0
	for _, s := range syms {
		if s.Kind != "const" && s.Kind != "var" {
			n++
		}
	}
	return n
}

// baseReceiver extracts the receiver's base type name from a method
// signature printed by go/printer, e.g. "func (c *Counter) Inc()" ->
// "Counter". It takes the last field of the first parenthesis group,
// strips a leading "*" and any type parameters, so "func (c
// *Counter[T any]) M()" also yields "Counter". Only called on
// symbols of kind "method".
func baseReceiver(signature string) string {
	open := strings.IndexByte(signature, '(')
	if open < 0 {
		return ""
	}
	rest := signature[open+1:]
	recv := rest
	if close := strings.IndexByte(rest, ')'); close >= 0 {
		recv = rest[:close]
	}
	fields := strings.Fields(recv)
	if len(fields) == 0 {
		return ""
	}
	typ := fields[len(fields)-1]
	if i := strings.IndexByte(typ, '['); i >= 0 {
		typ = typ[:i]
	}
	return strings.TrimPrefix(typ, "*")
}

func renderSummary(b *strings.Builder, files []FileEntry) {
	type dirInfo struct {
		count   int
		symbols int
	}
	dirs := map[string]*dirInfo{}
	for _, f := range files {
		d, ok := dirs[f.Package]
		if !ok {
			d = &dirInfo{}
			dirs[f.Package] = d
		}
		d.count++
		d.symbols += renderedSymbolCount(f.Symbols)
	}
	var keys []string
	for k := range dirs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d := dirs[k]
		dirName := k
		if dirName == "." {
			dirName = ""
		}
		fmt.Fprintf(b, "%s/: %d files, %d Go symbols\n", dirName, d.count, d.symbols)
	}
}

// goSymbols parses a Go file and extracts top-level symbols. The file
// is opened without following a symlink in any component (bound
// files stay inside the repo): a tracked file behind a link — or
// behind a symlinked parent directory — gets no symbols, so its
// target, possibly outside the repo, is never read.
func goSymbols(top, rel string) []Symbol {
	f, err := openInRepo(top, rel)
	if err != nil {
		return nil
	}
	defer f.Close()

	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, filepath.Join(top, rel), f, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}

	var syms []Symbol
	for _, decl := range node.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sig := funcSignature(fset, d)
			kind := "func"
			if d.Recv != nil {
				kind = "method"
			} else if strings.HasPrefix(d.Name.Name, "Test") {
				kind = "test"
			}
			syms = append(syms, Symbol{Kind: kind, Name: d.Name.Name, Signature: sig})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					syms = append(syms, Symbol{Kind: "type", Name: sp.Name.Name, Signature: "type " + sp.Name.Name})
				case *ast.ValueSpec:
					// Top-level consts and vars are indexed for
					// Knows but never rendered (see
					// renderedSymbolCount).
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for _, name := range sp.Names {
						syms = append(syms, Symbol{Kind: kind, Name: name.Name, Signature: kind + " " + name.Name})
					}
				}
			}
		}
	}
	return syms
}

// funcSignature prints a FuncDecl's signature (no body) using go/printer.
func funcSignature(fset *token.FileSet, d *ast.FuncDecl) string {
	var buf bytes.Buffer
	cfg := printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	// Temporarily nil the body.
	saved := d.Body
	d.Body = nil
	cfg.Fprint(&buf, fset, d)
	d.Body = saved
	return strings.TrimSpace(buf.String())
}

// parseLog parses the output of git log --format=%x00%h %cs --name-only.
// The format produces: \x00<hash> <date>\n<path1>\n<path2>\n... per commit.
// First occurrence per path wins (most recent).
func parseLog(out string) (commits, dates map[string]string) {
	commits = map[string]string{}
	dates = map[string]string{}

	// Split by \x00: first chunk is empty (before the first \x00).
	parts := strings.Split(out, "\x00")
	for _, part := range parts[1:] { // skip leading empty
		lines := strings.SplitN(part, "\n", 2)
		if len(lines) == 0 {
			continue
		}
		header := strings.TrimSpace(lines[0])
		fields := strings.Fields(header)
		if len(fields) < 2 {
			continue
		}
		hash, date := fields[0], fields[1]

		var filePart string
		if len(lines) == 2 {
			filePart = lines[1]
		}
		for _, p := range strings.Split(filePart, "\n") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, exists := commits[p]; !exists {
				commits[p] = hash
				dates[p] = date
			}
		}
	}
	return commits, dates
}

// matchesFilter reports whether a repo-relative path passes the filter.
// nil paths means no filter (all files pass). A path in the filter
// widens to its package directory.
func matchesFilter(path string, paths []string) bool {
	if len(paths) == 0 {
		return true
	}
	pathDir := filepath.Dir(path)
	for _, p := range paths {
		p = filepath.Clean(p)
		pDir := filepath.Dir(p)
		if pathDir == pDir {
			return true
		}
	}
	return false
}

// gitOutput runs a read-only git command in dir using repos.GitEnv().
func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = repos.GitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = strings.TrimSpace(msg[:i])
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return strings.TrimSpace(string(out)), nil
}
