package secrets

import (
	"strings"
	"testing"
)

// TestFindDetectsEachRule checks that one synthetic sample per rule is
// found under that rule's name, that the match offsets stay inside the
// sample, and that the documented non-secrets give no match at all.
func TestFindDetectsEachRule(t *testing.T) {
	// The samples are built at runtime by concatenation so no source
	// line itself matches a rule: this repo will be public, and the
	// publishing guard scans every tracked file.
	samples := map[string]string{
		"pem_private_key":  "-----BEGIN " + "RSA PRIVATE KEY-----",
		"aws_access_key":   "AKIA" + strings.Repeat("A", 16),
		"openai_style_key": "sk-" + strings.Repeat("a", 20),
		"github_token":     "ghp_" + strings.Repeat("a", 36),
		"slack_token":      "xoxb-" + "abcdefghij",
		"url_credentials":  "https://user:" + "pass@example.invalid/path",
		"assignment":       "secret = " + "\"sup3rsecretvalue\"",
	}
	for rule, sample := range samples {
		matches := Find(sample)
		found := false
		for _, m := range matches {
			if m.Start < 0 || m.End <= m.Start || m.End > len(sample) {
				t.Errorf("%s: match %+v has invalid offsets in %q", rule, m, sample)
			}
			if m.Rule == rule {
				found = true
			}
		}
		if !found {
			t.Errorf("Find(%q) = %v, want a match for rule %q", sample, ruleNames(matches), rule)
		}
		if !Contains(sample) {
			t.Errorf("Contains(%q) = false, want true", sample)
		}
	}

	for _, sample := range []string{"version 0.7.3rc1", "token budget 16k"} {
		if got := Find(sample); len(got) != 0 {
			t.Errorf("Find(%q) = %v, want no match", sample, got)
		}
		if Contains(sample) {
			t.Errorf("Contains(%q) = true, want false", sample)
		}
	}
}

func ruleNames(ms []Match) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Rule
	}
	return out
}

// TestRedact: Redact is the single helper every agent-facing and
// session surface uses to hide secret-matching text; a plain value
// passes through unchanged.
func TestRedact(t *testing.T) {
	if got := Redact("token: abcdef" + "123456"); got != "[hidden]" {
		t.Fatalf("Redact(secret) = %q, want [hidden]", got)
	}
	if got := Redact("8080"); got != "8080" {
		t.Fatalf("Redact(plain) = %q, want 8080", got)
	}
}
