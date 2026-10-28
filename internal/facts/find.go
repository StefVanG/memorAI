package facts

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/StefVanG/memorai/internal/secrets"
)

// Hit is one line of one file that contains the searched literal.
// Line is 1-based; Text is the line's content, replaced by hiddenLine
// when the line matches a secret pattern.
type Hit struct {
	File string
	Line int
	Text string
}

// hiddenLine replaces the text of a matching line that matches a
// secret pattern: hits are shown to agents later (MCP), so raw secret
// text must never leave the tool.
const hiddenLine = "[line hidden: matches a secret pattern]"

// maxFindSize is the largest file FindLiteral reads (2 MiB).
const maxFindSize = 2 << 20

// maxNulProbe is how far into a file FindLiteral looks for a NUL byte
// (the first 8 KiB) before classifying it as binary and skipping it.
const maxNulProbe = 8 << 10

// skipDirs are directory names FindLiteral never enters.
var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".venv":        true,
}

// FindLiteral reports every line under roots that contains literal.
// The match is byte-literal (strings.Contains, no regexp), so
// metacharacters in the literal — like the dots in "0.7.3rc1" — match
// only themselves. The walk never follows symlinks, never enters the
// skip directories (a root passed explicitly is still scanned), skips
// files over 2 MiB and files with a NUL byte in their first 8 KiB.
// A matching line that matches a secret pattern is reported with its
// text replaced by hiddenLine. An empty literal is refused: it would
// match every line. A read error is returned together with the hits
// found so far.
func FindLiteral(roots []string, literal string) ([]Hit, error) {
	if literal == "" {
		return nil, fmt.Errorf("memorai: empty literal would match every line")
	}
	var hits []Hit
	var failed error
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if failed == nil {
					failed = walkErr
				}
				return nil
			}
			// WalkDir never follows symlinks; the check makes the
			// contract explicit: a symlink stays a leaf.
			if d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				if p != root && skipDirs[d.Name()] {
					return fs.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				if failed == nil {
					failed = err
				}
				return nil
			}
			if info.Size() > maxFindSize {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				if failed == nil {
					failed = err
				}
				return nil
			}
			probe := data
			if len(probe) > maxNulProbe {
				probe = probe[:maxNulProbe]
			}
			if hasNul(probe) {
				return nil
			}
			for i, line := range strings.Split(string(data), "\n") {
				if !strings.Contains(line, literal) {
					continue
				}
				text := line
				if secrets.Contains(line) {
					text = hiddenLine
				}
				hits = append(hits, Hit{File: p, Line: i + 1, Text: text})
			}
			return nil
		})
		if err != nil && failed == nil {
			failed = err
		}
	}
	return hits, failed
}

// hasNul reports whether b contains a NUL byte.
func hasNul(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}
