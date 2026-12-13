package secrets

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math/rand"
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
		"docker_env_value": "ENV DB_PASSWORD " + "hunter2" + "hunter2",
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

// TestCleanDropsEachClass plants one canary per class: a whole PEM
// block (certain), a context token, a high-entropy token and a
// base64 blob (uncertain). Each canary is gone from the result,
// replaced by a single [dropped], and Dropped counts it in its own
// class.
func TestCleanDropsEachClass(t *testing.T) {
	// Canary bodies are built at runtime so no source line itself
	// carries a secret: this repo will be public.
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----\n" +
		"MIIEpAIBAAKCAQEA7v5x\nqR3mT8wY1zB4cD6fG9hJ\n" +
		"-----END " + "RSA PRIVATE KEY-----"

	contextToken := "a1b2c3d4e5f6g7h8i9j0k1l2" // 12 distinct pairs: H = log2(12) ~ 3.59

	entropyToken := "Xk9Lm2Np4Qr7St1Uv6Wz8Yb3Cd" // 26 distinct chars: H = log2(26) ~ 4.7

	var raw [36]byte
	for i := range raw {
		raw[i] = byte(i) // 0x00-0x1f are non-printable: 32 of 36 bytes
	}
	blob := base64.StdEncoding.EncodeToString(raw[:]) // 48 chars, decodes 89% non-printable

	cases := []struct {
		name    string
		text    string
		certain int
		uncert  int
	}{
		{"pem", "key material follows:\n" + pem + "\nend of material", 1, 0},
		{"context", "my key: " + contextToken, 0, 1},
		{"entropy", "the checksum was " + entropyToken, 0, 1},
		{"base64", "attachment: " + blob, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, d := Clean(tc.text)
			if strings.Count(got, "[dropped]") != 1 {
				t.Fatalf("Clean(%q) = %q, want exactly one [dropped]", tc.text, got)
			}
			if d.Certain != tc.certain || d.Uncertain != tc.uncert {
				t.Fatalf("Dropped = %+v, want {Certain: %d, Uncertain: %d}", d, tc.certain, tc.uncert)
			}
			for _, part := range []string{
				"MIIEpAIBAAKCAQEA7v5x",
				"RSA PRIVATE KEY",
				contextToken,
				entropyToken,
				blob,
			} {
				if strings.Contains(got, part) {
					t.Fatalf("Clean leaked canary %q in %q", part, got)
				}
			}
		})
	}

	// slashed-base64: a base64 blob that contains a "/" must still be
	// caught even though rules (a)/(b) now judge "/"-separated
	// segments. A neutral prefix keeps the drop in the uncertain class
	// (an "api_key=" prefix would be swallowed by the certain
	// assignment rule instead).
	t.Run("slashed-base64", func(t *testing.T) {
		var tok string
		for seed := 7; seed < 7+1000; seed++ {
			r := rand.New(rand.NewSource(int64(seed)))
			var raw [30]byte
			r.Read(raw[:])
			cand := base64.StdEncoding.EncodeToString(raw[:])
			if strings.Contains(cand, "/") && strings.ContainsAny(cand, "0123456789") {
				tok = cand
				break
			}
		}
		if tok == "" {
			t.Fatal("no base64 blob with a slash and a digit found in 1000 seeds")
		}
		got, d := Clean("attachment: " + tok)
		if strings.Contains(got, tok) {
			t.Fatalf("Clean leaked token in %q", got)
		}
		if d.Uncertain < 1 {
			t.Fatalf("Dropped = %+v, want Uncertain >= 1", d)
		}
	})
}

// TestCleanDockerEnvWhitespaceValue: a Dockerfile ENV/ARG line in
// the whitespace form (no = or :) whose key names a credential
// drops the value and keeps the instruction and the key; a key
// without a credential word and a value under eight chars are
// untouched.
func TestCleanDockerEnvWhitespaceValue(t *testing.T) {
	pass := "hunter2" + "hunter2"
	for _, tc := range []struct {
		name, in string
		keep     []string
	}{
		{"env-password", "ENV DB_PASSWORD " + pass, []string{"ENV DB_PASSWORD"}},
		{"arg-api-key", "ARG API_KEY " + pass, []string{"ARG API_KEY"}},
		{"arg-secret-lower", "ARG my_secret " + pass, []string{"ARG my_secret"}},
		{"env-password-short-value", "ENV DB_PASSWORD 1234", []string{"ENV DB_PASSWORD 1234"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, d := Clean(tc.in)
			for _, k := range tc.keep {
				if !strings.Contains(got, k) {
					t.Fatalf("Clean(%q) lost %q: %q", tc.in, k, got)
				}
			}
			if strings.Contains(got, pass) && tc.name != "env-password-short-value" {
				t.Fatalf("Clean(%q) kept the value: %q", tc.in, got)
			}
			if tc.name == "env-password-short-value" {
				if got != tc.in || d != (Dropped{}) {
					t.Fatalf("Clean(short value) = %q dropped %+v, want unchanged", got, d)
				}
			} else if d.Certain != 1 {
				t.Fatalf("Dropped = %+v, want one certain span (the value)", d)
			}
		})
	}
	// A key without a credential word is untouched.
	got, d := Clean("ENV NGINX_VERSION 1.27-alpine")
	if got != "ENV NGINX_VERSION 1.27-alpine" || d != (Dropped{}) {
		t.Fatalf("Clean(NGINX_VERSION) = %q dropped %+v, want unchanged", got, d)
	}
}

// TestCleanDockerEnvOwnMarker (Codex re-review): the docker ENV/ARG
// rule must not match its own replacement marker — a stored,
// already-cleaned quote (ENV DB_PASSWORD [dropped]) is not a secret:
// a marker is not a value, and a rule that matched it would refuse a
// clean backup restore and let repeated doctor runs grow the quote
// with the scrub marker. Cleaning the real line is idempotent: a
// second pass changes nothing.
func TestCleanDockerEnvOwnMarker(t *testing.T) {
	if got := Find("ENV DB_PASSWORD " + "[dropped]"); len(got) != 0 {
		t.Fatalf("Find(cleaned quote) = %v, want no match (the marker is not a value)", got)
	}
	val := "hunter2" + "hunter2"
	once, d1 := Clean("ENV DB_PASSWORD " + val)
	if once != "ENV DB_PASSWORD "+"[dropped]" {
		t.Fatalf("Clean = %q, want the value dropped and the marker kept", once)
	}
	if d1.Certain != 1 || d1.Uncertain != 0 {
		t.Fatalf("Dropped = %+v, want one certain span", d1)
	}
	twice, d2 := Clean(once)
	if twice != once {
		t.Fatalf("Clean is not idempotent on the cleaned line:\n first  %q\n second %q", once, twice)
	}
	if d2 != (Dropped{}) {
		t.Fatalf("second pass dropped %+v, want zero", d2)
	}
}

// TestCleanDockerEnvValueStartingWithBracket (Codex fix N): a real
// credential may start with [: [demo1234] is a value, not a marker,
// and the docker rule must still drop it. Only memorAI's own markers
// are not values — [dropped] and the doctor's scrub marker give no
// match — and Clean stays idempotent on the cleaned line.
func TestCleanDockerEnvValueStartingWithBracket(t *testing.T) {
	val := "[" + "demo1234" + "]"
	in := "ENV DB_PASSWORD " + val
	got := Find(in)
	if len(got) != 1 || got[0].Rule != "docker_env_value" {
		t.Fatalf("Find(%q) = %v, want the single docker_env_value match", in, ruleNames(got))
	}
	once, d1 := Clean(in)
	if once != "ENV DB_PASSWORD "+"[dropped]" {
		t.Fatalf("Clean(%q) = %q, want the value dropped and the marker kept", in, once)
	}
	if d1.Certain != 1 || d1.Uncertain != 0 {
		t.Fatalf("Dropped = %+v, want one certain span", d1)
	}
	twice, d2 := Clean(once)
	if twice != once || d2 != (Dropped{}) {
		t.Fatalf("Clean not idempotent on the cleaned line: second pass %q dropped %+v", twice, d2)
	}

	for _, marker := range []string{"[dropped]", "[removed by doctor]"} {
		cleaned := "ENV DB_PASSWORD " + marker
		if got := Find(cleaned); len(got) != 0 {
			t.Fatalf("Find(%q) = %v, want no match (the marker is not a value)", cleaned, ruleNames(got))
		}
		out, d := Clean(cleaned)
		if out != cleaned || d != (Dropped{}) {
			t.Fatalf("Clean(%q) = %q dropped %+v, want unchanged", cleaned, out, d)
		}
	}
}

// TestCleanKeepsIdentifiersAndPaths: identifiers and paths are not
// secrets. Long letters-only names, plain paths, module paths and
// date-stamped spec paths come back unchanged with nothing dropped.
func TestCleanKeepsIdentifiersAndPaths(t *testing.T) {
	cases := []string{
		"run TestRestoreRefusesDeclaredSizeLargerThanData again",
		"see /home/u/projects/app/ for it",
		"open /Users/x/Foundation/org/executor/docs/specs/2026-11-02-memorai-open-brief.md now",
		"the key lives in github.com/StefVanG/memorai/internal/store today",
		"it should pass TestLoadConfigReviewFallbackMinutesDefault now",
	}
	for _, text := range cases {
		t.Run(text, func(t *testing.T) {
			got, d := Clean(text)
			if got != text {
				t.Fatalf("Clean changed non-secret text:\n got %q\nwant %q", got, text)
			}
			if d != (Dropped{}) {
				t.Fatalf("Dropped = %+v, want zero", d)
			}
		})
	}
}

// TestCleanKeepsAbsolutePathsShapedLikeBase64: an absolute path made
// only of letters, digits and "/" is valid base64 text, and when its
// length is a multiple of four it decodes to mostly non-printable
// bytes — rule (c) used to drop it as an opaque blob (a macOS CI temp
// dir tripped the doctor's config scan). Absolute and ~/ paths are
// kept; the control shows a blob that starts with "/" is still
// dropped when a context word is near.
func TestCleanKeepsAbsolutePathsShapedLikeBase64(t *testing.T) {
	cases := []string{
		`roots: ["/var/folders/v7/8onvkqej1q5aqzccu5nuqi4s0000gn/T/TestSecretsNeverStored62324866/001/code"]`,
		"see /projects/api/go/x86/internal/code/repos now",
		"see /Projects2026/repos/code/home/home/test/node now",
		"see ~/projects/data/api/Projects2026/v2/code/data now",
	}
	for _, text := range cases {
		t.Run(text, func(t *testing.T) {
			got, d := Clean(text)
			if got != text {
				t.Fatalf("Clean changed a path:\n got %q\nwant %q", got, text)
			}
			if d != (Dropped{}) {
				t.Fatalf("Dropped = %+v, want zero", d)
			}
		})
	}
	// The control isolates rule (a): a slash-leading token whose one
	// segment is lowercase and digits only (so rule (b), which needs
	// upper case too, never fires) is kept with a neutral prefix and
	// dropped right after a context word.
	t.Run("leading-slash blob judged by rule (a) alone", func(t *testing.T) {
		tok := "/q7w3e9r1t5y8u2i6o4p0a7s3d9f1g5h8j2k6l4z0x8c"
		if got, d := Clean("the file is " + tok); strings.Contains(got, "[dropped]") || d != (Dropped{}) {
			t.Fatalf("out of context: Clean = %q, Dropped = %+v; want the token kept (rule (b) must not fire)", got, d)
		}
		got, d := Clean("the token is " + tok)
		if strings.Contains(got, tok) {
			t.Fatalf("in context: Clean leaked token in %q", got)
		}
		if d.Uncertain != 1 {
			t.Fatalf("in context: Dropped = %+v, want one uncertain span", d)
		}
	})
}

// TestCleanKeepsLegitTokens: commit IDs, digests, UUIDs, file paths,
// credential-free URLs and prose pass through with nothing dropped.
func TestCleanKeepsLegitTokens(t *testing.T) {
	var csum = sha1.Sum(nil)
	commit := hex.EncodeToString(csum[:])
	var dsum = sha256.Sum256(nil)
	digest := hex.EncodeToString(dsum[:])
	uuid := "550e8400-e29b-41d4-a716-446655440000"
	path := "/home/u/projects/app/internal/history/history.go"
	url := "https://github.com/org/repo"

	text := "commit " + commit + " and digest " + digest +
		" with id " + uuid +
		" at " + path +
		" and repo url " + url
	got, d := Clean(text)
	if got != text {
		t.Fatalf("Clean changed legit text:\n got %q\nwant %q", got, text)
	}
	if d != (Dropped{}) {
		t.Fatalf("Dropped = %+v, want zero", d)
	}
}

// TestCleanKeepsGeneratedNamePaths: a generated name — a PascalCase
// identifier with a numeric suffix, the shape of a temp test path —
// is not a credential and survives Clean with the whole path kept;
// a token that carries the same word structure but scatters its
// digits like a credential is still dropped.
func TestCleanKeepsGeneratedNamePaths(t *testing.T) {
	path := "env PATH=/usr/bin:/bin HOME=/var/folders/1b/" +
		"jhp61l_s1_v7l08hz3tw6t7c0000gn" +
		"/T/TestProbeRunsOnlyConfigured143530583/002"
	got, d := Clean(path)
	if got != path {
		t.Fatalf("Clean changed a generated test path:\n got %q\nwant %q", got, path)
	}
	if d != (Dropped{}) {
		t.Fatalf("Dropped = %+v, want zero", d)
	}
	// The control: the same word structure, digits scattered through
	// the name — a credential's shape — still dropped.
	scattered := "Key9Value7Token5Data3Stream1"
	out, dd := Clean("my key: " + scattered)
	if strings.Contains(out, scattered) {
		t.Fatalf("Clean leaked the scattered-digit token in %q", out)
	}
	if dd.Uncertain != 1 {
		t.Fatalf("Dropped = %+v, want one uncertain span", dd)
	}
}

// TestIdentifierExemptionNotInContext: the identifier exemption
// applies only out of context. A PascalCase word with a numeric
// suffix right after a context word is judged by rule (a) and
// dropped; the same word out of context, as a temp-path segment, is
// kept.
func TestIdentifierExemptionNotInContext(t *testing.T) {
	// The word is built at runtime, never a literal that looks like a
	// key: 24+ chars, PascalCase, its digits only as a suffix.
	var word string
	for _, p := range []string{"Test", "Identifier", "Exemption", "Word"} {
		word += p
	}
	word += "12345"
	if len(word) < 24 {
		t.Fatalf("word %q is %d chars, want at least 24", word, len(word))
	}

	for _, prefix := range []string{"my password is ", "token "} {
		got, d := Clean(prefix + word)
		if strings.Contains(got, word) {
			t.Fatalf("Clean kept the in-context word %q in %q", word, got)
		}
		if d.Certain != 0 || d.Uncertain != 1 {
			t.Fatalf("Dropped = %+v, want {Certain: 0, Uncertain: 1}", d)
		}
	}

	path := "/var/folders/" + "jhp61l_s1_v7l08hz3tw6t7c0000gn" + "/T/" + word + "/001"
	got, d := Clean(path)
	if got != path {
		t.Fatalf("Clean changed the out-of-context path:\n got %q\nwant %q", got, path)
	}
	if d != (Dropped{}) {
		t.Fatalf("Dropped = %+v, want zero", d)
	}
}

// TestCleanIdempotent: a second clean pass over cleaned text changes
// nothing, so Clean can be applied at every boundary.
func TestCleanIdempotent(t *testing.T) {
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA7v5x\n-----END " + "RSA PRIVATE KEY-----"
	var raw [36]byte
	for i := range raw {
		raw[i] = byte(i)
	}
	text := "commit abc123 and my key: " + "a1b2c3d4e5f6g7h8i9j0k1l2" +
		" plus " + "Xk9Lm2Np4Qr7St1Uv6Wz8Yb3Cd" +
		" and " + base64.StdEncoding.EncodeToString(raw[:]) +
		"\n" + pem

	once, d1 := Clean(text)
	twice, d2 := Clean(once)
	if twice != once {
		t.Fatalf("Clean is not idempotent:\n first %q\n second %q", once, twice)
	}
	if d2 != (Dropped{}) {
		t.Fatalf("second pass dropped %+v, want zero", d2)
	}
	if d1.Certain != 1 || d1.Uncertain != 3 {
		t.Fatalf("Dropped = %+v, want {Certain: 1, Uncertain: 3}", d1)
	}
}
