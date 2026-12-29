// patches.go: the file patches the tools yet to be connected build
// on. The JSON entry patch edits a tool's MCP registration in its
// JSON config file, order-preserving over jsonedit's document: the
// user's own entries, key order, number and string text and the
// trailing newline stay byte-identical. The marked TOML block writes
// a tool's TOML config as plain text — no TOML library: the block is
// ours — between two marker lines, and nothing outside them is ever
// touched.
package connect

import (
	"fmt"
	"strconv"
	"strings"
)

// jsonEntryPatch is the file patch for a tool's MCP registration in
// its JSON config file: it sets the value at path, creating missing
// parent objects (appended at the end of their parent) and refusing
// — with an error naming the file and the key — a node on the path
// that exists but is not an object, never replacing it: replacing it
// would drop the user's content. An equal entry leaves the input
// bytes unchanged; an entry that differs (an older binary path, say)
// is replaced. Unpatch removes the last key, and the parents the
// removal left empty go with it (a parent that holds anything else
// stays); a missing key or parent leaves the input unchanged. An
// empty or missing file is {}.
func jsonEntryPatch(file string, path []string, value func() jval) (
	patch func(old []byte) ([]byte, error),
	unpatch func(cur []byte) ([]byte, error),
) {

	if len(path) == 0 {
		err := fmt.Errorf("not edited: %s: an empty path", file)
		return func(_ []byte) ([]byte, error) { return nil, err },
			func(_ []byte) ([]byte, error) { return nil, err }
	}
	// walkTo returns the object that holds the key at the end of
	// path, following path[:len-1]; a missing parent is created
	// (appended at the end of its parent) when create is set, and
	// reported as a nil object otherwise. A parent on the path that
	// exists but is not an object is refused, never replaced:
	// replacing it would drop the user's content.
	walkTo := func(doc *jobj, create bool) (*jobj, error) {
		cur := doc
		for _, key := range path[:len(path)-1] {
			v := cur.get(key)
			if v == nil {
				if !create {
					return nil, nil
				}
				next := &jobj{}
				cur.set(key, next)
				cur = next
				continue
			}
			obj, ok := v.(*jobj)
			if !ok {
				return nil, fmt.Errorf("not edited: %s: %q is not an object", file, key)
			}
			cur = obj
		}
		return cur, nil
	}
	patch = func(old []byte) ([]byte, error) {
		doc, err := jsonDoc(old)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		parent, err := walkTo(doc, true)
		if err != nil {
			return nil, err
		}
		last := path[len(path)-1]
		if parent.get(last) != nil {
			// An entry is already there — memorAI's own, or one the
			// user configured: it is left alone, never replaced (a
			// user's options would be lost, and the undo could not
			// give them back).
			return old, nil
		}
		parent.set(last, value())
		return encodeOrdered(file, doc, old)
	}
	unpatch = func(cur []byte) ([]byte, error) {
		doc, err := jsonDoc(cur)
		if err != nil {
			return nil, fmt.Errorf("not edited: %s: %v", file, err)
		}
		parent, err := walkTo(doc, false)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			// A missing parent: the entry was never set.
			return cur, nil
		}
		last := path[len(path)-1]
		if existing := parent.get(last); existing == nil || !jvalEqual(existing, value()) {
			// A missing key, or an entry that is not the one the
			// patch writes (the user changed or replaced it): the
			// file stays as it is.
			return cur, nil
		}
		// The last key is removed, then every parent on the path the
		// removal left empty, innermost first: a patch that created
		// mcp.servers takes them away again, so unpatch(patch(x)) is
		// x. A parent that still holds anything stays.
		parent.remove(last)
		for i := len(path) - 2; i >= 0; i-- {
			holder, err := walkPrefix(doc, path[:i])
			if err != nil || holder == nil {
				break
			}
			child, _ := holder.get(path[i]).(*jobj)
			if child == nil || !child.empty() {
				break
			}
			holder.remove(path[i])
		}
		return encodeOrdered(file, doc, cur)
	}
	return patch, unpatch
}

// walkPrefix returns the object at the end of prefix in doc (doc
// itself for an empty prefix), or nil when a step is missing or not
// an object.
func walkPrefix(doc *jobj, prefix []string) (*jobj, error) {
	cur := doc
	for _, key := range prefix {
		next, ok := cur.get(key).(*jobj)
		if !ok {
			return nil, nil
		}
		cur = next
	}
	return cur, nil
}

// jvalEqual reports whether two nodes carry the same JSON value: on
// decoded content (a number's value, not its text; object key order
// and raw forms aside), so a file the owner hand-formatted
// differently is still recognised as "our entry" and left untouched.
func jvalEqual(a, b jval) bool {
	switch x := a.(type) {
	case *jobj:
		y, ok := b.(*jobj)
		if !ok || len(x.pairs) != len(y.pairs) {
			return false
		}
		for _, p := range x.pairs {
			q := y.get(p.key)
			if q == nil || !jvalEqual(p.v, q) {
				return false
			}
		}
		return true
	case *jarr:
		y, ok := b.(*jarr)
		if !ok || len(x.items) != len(y.items) {
			return false
		}
		for i := range x.items {
			if !jvalEqual(x.items[i], y.items[i]) {
				return false
			}
		}
		return true
	case jstr:
		y, ok := b.(jstr)
		return ok && x.s == y.s
	case jnum:
		// A number is compared by value (1.0 and 1 are the same
		// entry), falling back to the text when it is not a float
		// at all.
		y, ok := b.(jnum)
		if !ok {
			return false
		}
		if af, aerr := strconv.ParseFloat(x.text, 64); aerr == nil {
			if bf, berr := strconv.ParseFloat(y.text, 64); berr == nil {
				return af == bf
			}
		}
		return x.text == y.text
	case jbool:
		y, ok := b.(jbool)
		return ok && x.b == y.b
	case jnull:
		_, ok := b.(jnull)
		return ok
	default:
		return false
	}
}

// tomlBlockPatch is the file patch for a tool's TOML config file:
// block — the text between the two marker lines, without a trailing
// newline — sits between
//
//	# memorai:begin (written by memorai connect; memorai connect --undo removes it)
//	# memorai:end
//
// and nothing outside the markers is ever touched. There is no TOML
// library: the block is ours and the edit is text. Patch appends the
// block — one blank line before it when the file is not empty and
// ends with a newline — and the result ends with a newline; a marked
// block already there is replaced in place, the input bytes
// unchanged when the block is already there. Unpatch removes the
// marker lines and everything between them, plus the one line
// terminator Patch wrote before the begin marker — the blank line
// for a file that ended with a newline, the terminator Patch added
// for one that did not: unpatch(patch(x)) is x exactly. A begin
// marker without an end marker is an error naming the file: a
// half-removed block is never edited or guessed at.
func tomlBlockPatch(file, block string) (
	patch func(old []byte) ([]byte, error),
	unpatch func(cur []byte) ([]byte, error),
) {
	const begin = "# memorai:begin (written by memorai connect; memorai connect --undo removes it)"
	const end = "# memorai:end"
	marked := begin + "\n" + block + "\n" + end

	// bounds finds the marked block in s: beginAt the start of the
	// begin line, endAt the start of the end line, endAfter the end
	// of the end line (past its newline when there is one). Both
	// markers must start their line; a begin without an end is an
	// error naming the file.
	bounds := func(s string) (found bool, beginAt, endAt, endAfter int, err error) {
		// The begin marker counts only as a whole line: a mention
		// inside a line (in a string, say) is not the block.
		i := -1
		if strings.HasPrefix(s, begin+"\n") || s == begin {
			i = 0
		} else if k := strings.Index(s, "\n"+begin+"\n"); k >= 0 {
			i = k + 1
		} else if strings.HasSuffix(s, "\n"+begin) {
			i = len(s) - len(begin)
		}
		if i < 0 {
			return false, 0, 0, 0, nil
		}
		rest := s[i+len(begin):]
		j := strings.Index(rest, end)
		if j <= 0 || rest[j-1] != '\n' {
			return false, 0, 0, 0,
				fmt.Errorf("not edited: %s: the memorAI block has no end marker", file)
		}
		endAt = i + len(begin) + j
		endAfter = endAt + len(end)
		if k := strings.IndexByte(s[endAfter:], '\n'); k >= 0 {
			endAfter += k + 1
		}
		return true, i, endAt, endAfter, nil
	}
	patch = func(old []byte) ([]byte, error) {
		s := string(old)
		found, beginAt, endAt, endAfter, err := bounds(s)
		if err != nil {
			return nil, err
		}
		if found {
			// A marked block is replaced in place: the bytes stay
			// unchanged when the block is already there.
			if s[beginAt+len(begin)+1:endAt] == block+"\n" {
				return old, nil
			}
			out := s[:beginAt] + marked
			if endAfter > endAt+len(end) {
				// The end line carried a newline: keep one.
				out += "\n"
			}
			return []byte(out + s[endAfter:]), nil
		}
		// No marked block: append it, the result ending with a
		// newline. Exactly one newline goes before the begin
		// marker: the blank line for a file that ends with a
		// newline, and the line terminator for one that does not —
		// the two files must patch to different bytes, and the
		// unpatch removes exactly that one newline, giving back
		// the original bytes exactly either way.
		if len(strings.TrimSpace(s)) == 0 {
			return []byte(marked + "\n"), nil
		}
		return []byte(s + "\n" + marked + "\n"), nil
	}
	unpatch = func(cur []byte) ([]byte, error) {
		s := string(cur)
		found, beginAt, _, endAfter, err := bounds(s)
		if err != nil {
			return nil, err
		}
		if !found {
			return cur, nil
		}
		at := beginAt
		if at > 0 {
			// The line terminator Patch wrote before the begin
			// marker goes too: the blank line for a file that
			// ended with a newline, the terminator Patch added for
			// one that did not — so the original bytes come back
			// exactly.
			at--
		}
		return []byte(s[:at] + s[endAfter:]), nil
	}
	return patch, unpatch
}
