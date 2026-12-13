// Package secrets detects credential-like patterns in text. The rule
// names are part of the memorAI interface: classification and the
// hard floors key on them, so renaming a rule is a breaking change.
package secrets

import (
	"encoding/base64"
	"math"
	"regexp"
	"sort"
	"strings"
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
	// dropGroup selects the capture group whose span is the match
	// (0 = the whole match): the docker ENV/ARG rule names the whole
	// line but drops only its value — the instruction and the key
	// stay, so the reader sees what the line was.
	dropGroup int
	// skipPrefixes lists memorAI's own replacement markers: a value
	// that starts with one is a marker, not a secret. The prefix is
	// checked against the text at the match start, not the captured
	// group: the doctor's marker spans spaces, and the value group
	// stops at the first one.
	skipPrefixes []string
}

// rules lists every pattern memorAI treats as a secret.
var rules = []rule{
	{"pem_private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`), 0, nil},
	{"aws_access_key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`), 0, nil},
	{"openai_style_key", regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`), 0, nil},
	{"github_token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`), 0, nil},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`), 0, nil},
	{"url_credentials", regexp.MustCompile(`[a-z]+://[^/\s:@]+:[^@\s]+@`), 0, nil},
	{"assignment", regexp.MustCompile(`(?i)(api[_-]?key|secret|token|passw(or)?d)\s*[:=]\s*["']?[^\s"']{8,}`), 0, nil},
	// A Dockerfile ENV/ARG line in the whitespace form —
	// "ENV DB_PASSWORD hunter2hunter2", no = or :, which the
	// assignment rule does not see — whose key contains a
	// credential word (api_key, apikey, api-key, secret, token,
	// password, passwd, case-insensitive): the value, eight or more
	// non-space chars, is a secret; the key stays. A value that
	// starts with one of the markers in skipPrefixes is not a value
	// and Find skips it: a rule that matched its own marker would
	// re-scrub a clean quote on every run. A credential that starts
	// with [ but is not a marker is still caught.
	{"docker_env_value", regexp.MustCompile(`(?im)^[ \t]*(?:ENV|ARG)[ \t]+[A-Za-z0-9_.-]*(?:api[_-]?key|secret|token|passw(?:or)?d)[A-Za-z0-9_.-]*[ \t]+(\S{8,})`), 1, []string{droppedSpan, doctorScrubMarker}},
}

// Find returns every pattern detected in text, sorted by Start and
// then by rule name. The same span can appear under several rules.
func Find(text string) []Match {
	var out []Match
	for _, r := range rules {
		if r.dropGroup == 0 {
			for _, idx := range r.re.FindAllStringIndex(text, -1) {
				out = append(out, Match{Rule: r.name, Start: idx[0], End: idx[1]})
			}
			continue
		}
		for _, idx := range r.re.FindAllStringSubmatchIndex(text, -1) {
			lo, hi := idx[2*r.dropGroup], idx[2*r.dropGroup+1]
			if lo < 0 {
				continue
			}
			if hasAnyPrefix(text[lo:], r.skipPrefixes) {
				continue
			}
			out = append(out, Match{Rule: r.name, Start: lo, End: hi})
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

// hasAnyPrefix reports whether s begins with one of prefixes.
func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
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

// Dropped counts the spans Clean removed, by class.
type Dropped struct {
	Certain   int // known patterns, including PEM blocks
	Uncertain int // high-entropy tokens
}

const droppedSpan = "[dropped]"

// doctorScrubMarker is the span the doctor's scrub writes over a
// removed secret (see doctor.scrubMarker). secrets must not import
// doctor (doctor imports secrets), so the literal lives here too —
// keep the two in sync if doctor changes it.
const doctorScrubMarker = "[removed by doctor]"

type span struct {
	start   int
	end     int
	certain bool
}

var (
	// pemBeginRe captures the label of a PEM private-key header. The
	// footer is searched separately for the same label: RE2 has no
	// backreferences.
	pemBeginRe = regexp.MustCompile(`-----BEGIN ([A-Z ]*PRIVATE KEY)-----`)

	// tokenRe is the maximal run of characters a secret token is
	// made of.
	tokenRe = regexp.MustCompile(`[A-Za-z0-9+/=_-]+`)

	// Kept shapes: commit IDs and digests, and UUIDs, are legitimate
	// identifiers, never secret tokens.
	hexDigestRe = regexp.MustCompile(`^[0-9a-f]{40}$|^[0-9a-f]{64}$`)
	uuidRe      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

	// b64Re is standard base64 with optional padding, no dash or
	// underscore.
	b64Re = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
)

// contextWords near a token suggest the token is a credential.
var contextWords = []string{
	"key", "token", "secret", "pass", "auth", "bearer", "credential", "cookie",
}

// Clean returns text with each secret span replaced by [dropped], and
// the count of spans dropped per class. It is CleanWith with the
// dropped marker.
func Clean(text string) (string, Dropped) {
	return CleanWith(text, droppedSpan)
}

// CleanWith is Clean with each secret span replaced by replacement
// instead of the dropped marker. The class detection is shared
// verbatim: the doctor's scrub (phase 2, task 7) judges with the
// same rules but marks the removed span with its own marker, so a
// scrubbed store row is told from a Cleaned one. Certain spans are
// the known patterns plus whole PEM private-key blocks; uncertain
// spans are high-entropy tokens. Overlapping spans merge into one.
// Values are never kept in redacted form: they are dropped and
// counted.
func CleanWith(text, replacement string) (string, Dropped) {
	var spans []span
	for _, m := range Find(text) {
		spans = append(spans, span{start: m.Start, end: m.End, certain: true})
	}
	for _, m := range pemBeginRe.FindAllStringSubmatchIndex(text, -1) {
		label := text[m[2]:m[3]]
		footer := regexp.MustCompile(`-----END ` + regexp.QuoteMeta(label) + `-----`)
		if em := footer.FindStringIndex(text[m[1]:]); em != nil {
			spans = append(spans, span{start: m[0], end: m[1] + em[1], certain: true})
		}
	}
	for _, idx := range tokenRe.FindAllStringIndex(text, -1) {
		tok := text[idx[0]:idx[1]]
		if len(tok) < 24 || hexDigestRe.MatchString(tok) || uuidRe.MatchString(tok) {
			continue
		}
		if uncertain(tok, text[:idx[0]]) {
			spans = append(spans, span{start: idx[0], end: idx[1]})
		}
	}
	spans = mergeSpans(spans)

	var d Dropped
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, sp := range spans {
		if sp.certain {
			d.Certain++
		} else {
			d.Uncertain++
		}
		b.WriteString(text[last:sp.start])
		b.WriteString(replacement)
		last = sp.end
	}
	b.WriteString(text[last:])
	return b.String(), d
}

// mergeSpans sorts spans and merges overlapping ones; a merged span is
// certain when any of its parts is certain.
func mergeSpans(in []span) []span {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool {
		if in[i].start != in[j].start {
			return in[i].start < in[j].start
		}
		return in[i].end > in[j].end
	})
	out := []span{in[0]}
	for _, sp := range in[1:] {
		last := &out[len(out)-1]
		if sp.start < last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
			last.certain = last.certain || sp.certain
		} else {
			out = append(out, sp)
		}
	}
	return out
}

// uncertain reports whether tok is likely a credential. Identifiers
// and paths are not secrets, and a path's entropy comes from joining
// its pieces, so rules (a) and (b) are judged on each "/"-separated
// segment of the token; random tokens of 24 or more chars almost
// always contain a digit, so a segment is considered only when it is
// at least 24 chars and mixes digits and letters. A segment that has
// the shape of a program identifier (a PascalCase name with a numeric
// suffix, like a generated test path) is not a credential and is
// never dropped — but only out of context: when a context word is
// near, rule (a) judges the segment as before. When any segment
// matches, the whole token is dropped as one span.
//
// (a) a segment within 40 chars of a context word, at 3.5 bits/char
// of entropy or more; (b) a segment out of context, at 4.3 bits/char
// or more and mixing upper, lower and digits; (c) the whole token as
// standard base64 of 40+ chars that mixes digits and letters and
// decodes to at least 50% non-printable bytes, unless it starts with
// "/" (an absolute path, see opaqueBase64).
func uncertain(tok, before string) bool {
	if len(before) > 40 {
		before = before[len(before)-40:]
	}
	near := nearKeyword(before)
	for _, seg := range strings.Split(tok, "/") {
		if len(seg) < 24 || !hasDigitAndLetter(seg) {
			continue
		}
		if !near && identifierLike(seg) {
			continue
		}
		h := shannon(seg)
		if near && h >= 3.5 {
			return true
		}
		var upper, lower, digit bool
		for i := 0; i < len(seg); i++ {
			switch c := seg[i]; {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			}
		}
		if h >= 4.3 && upper && lower && digit {
			return true
		}
	}
	return opaqueBase64(tok)
}

// hasDigitAndLetter reports whether s contains at least one ASCII
// digit and at least one ASCII letter.
func hasDigitAndLetter(s string) bool {
	var digit, letter bool
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			letter = true
		}
		if digit && letter {
			return true
		}
	}
	return false
}

// identifierLike reports whether s has the shape of a program
// identifier rather than a credential: its letters carry word
// structure — a lowercase letter followed by an uppercase one, the
// boundary of a PascalCase name — and its digits form a single
// contiguous run touching one end of the name, the numeric suffix a
// tooling generates (a test name plus a counter, in a temp path).
// Random credentials scatter their digits through the name, so their
// digits never form one end run, and the rule only exempts that
// named shape.
func identifierLike(s string) bool {
	first, last, count := -1, -1, 0
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= '0' && c <= '9' {
			if first < 0 {
				first = i
			}
			last, count = i, count+1
		}
	}
	if count == 0 || count != last-first+1 || (first != 0 && last != len(s)-1) {
		return false
	}
	for i := 1; i < len(s); i++ {
		a, b := s[i-1], s[i]
		if a >= 'a' && a <= 'z' && b >= 'A' && b <= 'Z' {
			return true
		}
	}
	return false
}

func nearKeyword(before string) bool {
	lb := strings.ToLower(before)
	for _, w := range contextWords {
		if strings.Contains(lb, w) {
			return true
		}
	}
	return false
}

// shannon is the byte entropy of s in bits per character.
func shannon(s string) float64 {
	n := len(s)
	var c [256]int
	for i := 0; i < n; i++ {
		c[s[i]]++
	}
	h := 0.0
	for _, k := range c {
		if k == 0 {
			continue
		}
		p := float64(k) / float64(n)
		h -= p * math.Log2(p)
	}
	return h
}

// opaqueBase64 reports whether tok is standard base64 of 40 or more
// chars that decodes to at least half non-printable bytes. It also
// requires a digit and a letter: a pure-letter blob is
// indistinguishable from a long identifier. A token that starts with
// "/" is an absolute (or ~/) path, not a blob: a path of letters,
// digits and slashes is valid base64 text and, at a length divisible
// by four, decodes to mostly non-printable bytes — about a third of
// such paths used to be dropped. The cost: a blob whose first char
// is "/" (1 in 64 of uniformly random blobs) is no longer judged
// here; near a context word rule (a) still judges its segments of 24
// chars or more, and out of context rule (b) still catches a segment
// that mixes upper, lower and digits at high entropy.
func opaqueBase64(tok string) bool {
	if strings.HasPrefix(tok, "/") {
		return false
	}
	if len(tok) < 40 || !hasDigitAndLetter(tok) || !b64Re.MatchString(tok) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(tok)
	if err != nil {
		return false
	}
	non := 0
	for _, b := range raw {
		if b < 0x20 || b > 0x7e {
			non++
		}
	}
	return non*2 >= len(raw)
}
