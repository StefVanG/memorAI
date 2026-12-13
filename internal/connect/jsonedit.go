// jsonedit.go: the order-preserving JSON document connect edits in
// the user-owned tool settings files. A re-encode of a file in the
// two-space form the tools write changes only what was edited: object
// key order is kept, numbers keep their literal text (1.0 stays 1.0,
// not 1), strings are not HTML-escaped, empty containers stay as
// written, and the original's trailing newline is preserved.
package connect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// jval is one node of a settings document. Scalars are value types;
// containers are pointers, so an edit found by walking the tree mutates
// the stored node in place.
type jval interface {
	encode(sb *strings.Builder, depth int)
}

type (
	jnull struct{}
	jbool struct{ b bool }
	jstr  struct{ s string }
	jnum  struct{ text string }
	jarr  struct{ items []jval }
	jobj  struct{ pairs []jkv }
	jkv   struct {
		key string
		v   jval
	}
)

func (jnull) encode(sb *strings.Builder, depth int) { sb.WriteString("null") }

func (v jbool) encode(sb *strings.Builder, depth int) {
	if v.b {
		sb.WriteString("true")
	} else {
		sb.WriteString("false")
	}
}

func (v jstr) encode(sb *strings.Builder, depth int) { sb.WriteString(jsonString(v.s)) }

func (v jnum) encode(sb *strings.Builder, depth int) { sb.WriteString(v.text) }

func (v *jarr) encode(sb *strings.Builder, depth int) {
	if len(v.items) == 0 {
		sb.WriteString("[]")
		return
	}
	child := strings.Repeat("  ", depth+1)
	close_ := strings.Repeat("  ", depth)
	sb.WriteString("[\n")
	for i, item := range v.items {
		sb.WriteString(child)
		item.encode(sb, depth+1)
		if i < len(v.items)-1 {
			sb.WriteString(",")
		}
		sb.WriteString("\n")
	}
	sb.WriteString(close_)
	sb.WriteString("]")
}

func (v *jobj) encode(sb *strings.Builder, depth int) {
	if len(v.pairs) == 0 {
		sb.WriteString("{}")
		return
	}
	child := strings.Repeat("  ", depth+1)
	close_ := strings.Repeat("  ", depth)
	sb.WriteString("{\n")
	for i, p := range v.pairs {
		sb.WriteString(child)
		sb.WriteString(jsonString(p.key))
		sb.WriteString(": ")
		p.v.encode(sb, depth+1)
		if i < len(v.pairs)-1 {
			sb.WriteString(",")
		}
		sb.WriteString("\n")
	}
	sb.WriteString(close_)
	sb.WriteString("}")
}

// get returns the value stored under key, or nil when absent.
func (o *jobj) get(key string) jval {
	for _, p := range o.pairs {
		if p.key == key {
			return p.v
		}
	}
	return nil
}

// set replaces the value stored under key, or appends the pair at the
// end when the key is absent: a new hooks object or SessionStart list
// lands at the end of its parent, never reordered.
func (o *jobj) set(key string, v jval) {
	for i := range o.pairs {
		if o.pairs[i].key == key {
			o.pairs[i].v = v
			return
		}
	}
	o.pairs = append(o.pairs, jkv{key: key, v: v})
}

// remove drops the pair under key; a missing key is a no-op.
func (o *jobj) remove(key string) {
	for i, p := range o.pairs {
		if p.key == key {
			o.pairs = append(o.pairs[:i], o.pairs[i+1:]...)
			return
		}
	}
}

func (o *jobj) empty() bool { return len(o.pairs) == 0 }

// jsonString encodes one JSON string without HTML escaping, so the
// & < > the owner's configs carry come back unchanged.
func jsonString(s string) string {
	var sb bytes.Buffer
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		// A string never fails to encode.
		panic(err)
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

// parseJSON decodes data into an order-preserving document and refuses
// trailing data after the top-level value.
func parseJSON(data []byte) (jval, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseJSONValue(dec)
	if err != nil {
		return nil, err
	}
	// Only whitespace may follow the top-level value.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after the JSON object")
	}
	return v, nil
}

// parseJSONValue parses the value whose first token is next in the
// stream. json.Decoder.Token auto-skips the , and : delimiters.
func parseJSONValue(dec *json.Decoder) (jval, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return parseJSONValueTok(dec, tok)
}

// parseJSONValueTok parses a value whose first token was already read.
func parseJSONValueTok(dec *json.Decoder, tok json.Token) (jval, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return parseJSONObject(dec)
		case '[':
			return parseJSONArray(dec)
		}
		return nil, fmt.Errorf("unexpected %q", rune(t))
	case string:
		return jstr{s: t}, nil
	case json.Number:
		return jnum{text: t.String()}, nil
	case bool:
		return jbool{b: t}, nil
	case nil:
		return jnull{}, nil
	}
	return nil, fmt.Errorf("unexpected token %T", tok)
}

// parseJSONObject parses an object whose opening { was just read.
func parseJSONObject(dec *json.Decoder) (jval, error) {
	o := &jobj{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if d, ok := tok.(json.Delim); ok && d == '}' {
			return o, nil
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("expected an object key")
		}
		v, err := parseJSONValue(dec)
		if err != nil {
			return nil, err
		}
		o.pairs = append(o.pairs, jkv{key: key, v: v})
	}
}

// parseJSONArray parses an array whose opening [ was just read.
func parseJSONArray(dec *json.Decoder) (jval, error) {
	a := &jarr{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if d, ok := tok.(json.Delim); ok && d == ']' {
			return a, nil
		}
		v, err := parseJSONValueTok(dec, tok)
		if err != nil {
			return nil, err
		}
		a.items = append(a.items, v)
	}
}
