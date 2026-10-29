// Package secrets detects credential-like patterns in text. The rule
// names are part of the memorAI interface: classification and the
// hard floors key on them, so renaming a rule is a breaking change.
package secrets

import (
	"regexp"
	"sort"
)

// Match reports one detected pattern. Start and End are byte offsets
// into the scanned text; End is exclusive.
type Match struct {
	Rule  string
	Start int
	End   int
}

type rule struct {
	name string
	re   *regexp.Regexp
}

// rules lists every pattern memorAI treats as a secret.
var rules = []rule{
	{"pem_private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"aws_access_key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"openai_style_key", regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`)},
	{"github_token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`)},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"url_credentials", regexp.MustCompile(`[a-z]+://[^/\s:@]+:[^@\s]+@`)},
	{"assignment", regexp.MustCompile(`(?i)(api[_-]?key|secret|token|passw(or)?d)\s*[:=]\s*["']?[^\s"']{8,}`)},
}

// Find returns every pattern detected in text, sorted by Start and
// then by rule name. The same span can appear under several rules.
func Find(text string) []Match {
	var out []Match
	for _, r := range rules {
		for _, idx := range r.re.FindAllStringIndex(text, -1) {
			out = append(out, Match{Rule: r.name, Start: idx[0], End: idx[1]})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Start != out[j].Start {
			return out[i].Start < out[j].Start
		}
		return out[i].Rule < out[j].Rule
	})
	return out
}

// Contains reports whether text matches any rule.
func Contains(text string) bool {
	return len(Find(text)) > 0
}

// Redact returns hidden when text matches any rule, else text. It is
// the single redaction helper for every agent-facing and session
// surface: fact values, edit old/new text, proposal values.
func Redact(text string) string {
	if Contains(text) {
		return "[hidden]"
	}
	return text
}
