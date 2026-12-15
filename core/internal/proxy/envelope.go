package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

// reqEnvelope is a request body parsed once at the top level. Each top-level
// value stays as a sub-slice of the received bytes, so nothing is decoded and
// re-encoded unless a caller changes it: big integers keep their digits, key
// order is kept, and an untouched body is forwarded as the received bytes.
//
// Only the values a caller changes are encoded (Set, SetMessages). Bytes()
// re-splices the untouched values in their original order and appends new keys
// at the end.
type reqEnvelope struct {
	raw    []byte                     // as received
	keys   []string                   // top-level key order as received (new keys appended)
	fields map[string]json.RawMessage // untouched values are sub-slices of raw

	Model  string // "model", unquoted at parse time (or after Set("model", string))
	Stream bool   // "stream": true

	// msgKey is "messages" or "input", whichever the body carries (default
	// "messages"). msgs decodes that array lazily; the elements are sub-slices.
	msgKey    string
	msgs      []json.RawMessage
	msgsReady bool
	msgsSet   bool // msgs replaced the array; Bytes writes it from msgs

	dirty bool
	out   []byte // cached re-spliced body while dirty
}

var errNotObject = errors.New("request body is not a JSON object")

// parseEnvelope validates b and splits its top level. The scan allocates the
// key strings and the map only; values are not copied.
func parseEnvelope(b []byte) (*reqEnvelope, error) {
	if !json.Valid(b) {
		return nil, errNotObject
	}
	i := skipJSONSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, errNotObject
	}
	env := &reqEnvelope{raw: b, fields: map[string]json.RawMessage{}, msgKey: "messages"}
	i++
	for {
		i = skipJSONSpace(b, i)
		if i >= len(b) {
			return nil, errNotObject
		}
		if b[i] == '}' {
			break
		}
		if b[i] == ',' {
			i++
			continue
		}
		kend := scanJSONString(b, i)
		if kend < 0 {
			return nil, errNotObject
		}
		key, err := unquoteJSONString(b[i:kend])
		if err != nil {
			return nil, err
		}
		i = skipJSONSpace(b, kend)
		if i >= len(b) || b[i] != ':' {
			return nil, errNotObject
		}
		i = skipJSONSpace(b, i+1)
		vend := scanJSONValue(b, i)
		if vend < 0 {
			return nil, errNotObject
		}
		if _, seen := env.fields[key]; !seen {
			env.keys = append(env.keys, key)
		}
		env.fields[key] = b[i:vend:vend]
		i = vend
	}
	if m, ok := env.fields["model"]; ok {
		_ = json.Unmarshal(m, &env.Model)
	}
	if s, ok := env.fields["stream"]; ok {
		_ = json.Unmarshal(s, &env.Stream)
	}
	if _, ok := env.fields["messages"]; !ok {
		if _, ok := env.fields["input"]; ok {
			env.msgKey = "input"
		}
	}
	return env, nil
}

// Set encodes v as the value of key and marks the body dirty. Only v is
// encoded; every other value is spliced in as received.
func (e *reqEnvelope) Set(key string, v any) error {
	enc, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, ok := e.fields[key]; !ok {
		e.keys = append(e.keys, key)
	}
	e.fields[key] = enc
	e.touch(key)
	if key == "model" {
		if s, ok := v.(string); ok {
			e.Model = s
		}
	}
	if key == "stream" {
		if b, ok := v.(bool); ok {
			e.Stream = b
		}
	}
	return nil
}

// Delete removes key from the body, if present, and marks the body dirty.
func (e *reqEnvelope) Delete(key string) {
	if _, ok := e.fields[key]; !ok {
		return
	}
	delete(e.fields, key)
	for i, k := range e.keys {
		if k == key {
			e.keys = append(e.keys[:i:i], e.keys[i+1:]...)
			break
		}
	}
	e.touch(key)
	if key == "model" {
		e.Model = ""
	}
	if key == "stream" {
		e.Stream = false
	}
}

// Messages returns the elements of the "messages" array (or "input" for
// responses-shaped bodies). A body without either returns nil. The result is
// decoded once and cached until SetMessages.
func (e *reqEnvelope) Messages() ([]json.RawMessage, error) {
	if e.msgsReady {
		return e.msgs, nil
	}
	v, ok := e.fields[e.msgKey]
	if !ok {
		e.msgsReady = true
		return nil, nil
	}
	elems, err := splitJSONArray(v)
	if err != nil {
		return nil, err
	}
	e.msgs, e.msgsReady = elems, true
	return elems, nil
}

// SetMessages replaces the message array (under the key Messages reads) and
// marks the body dirty. The array is written once, by Bytes.
func (e *reqEnvelope) SetMessages(m []json.RawMessage) {
	if _, ok := e.fields[e.msgKey]; !ok {
		e.keys = append(e.keys, e.msgKey)
		e.fields[e.msgKey] = json.RawMessage("[]")
	}
	e.msgs, e.msgsReady, e.msgsSet = m, true, true
	e.dirty = true
	e.out = nil
}

// Bytes returns the body to forward. When nothing was changed it is the
// received slice itself; otherwise the keys are written in their original
// order with the changed values encoded, and new keys follow at the end.
func (e *reqEnvelope) Bytes() []byte {
	if !e.dirty {
		return e.raw
	}
	if e.out != nil {
		return e.out
	}
	// Size the output exactly so it is allocated once.
	size := 2
	n := 0
	keys := make([][]byte, 0, len(e.keys))
	for _, k := range e.keys {
		v, ok := e.fields[k]
		if !ok {
			continue
		}
		kb, _ := json.Marshal(k)
		keys = append(keys, kb)
		vl := len(v)
		if e.msgsSet && k == e.msgKey {
			vl = msgsArrayLen(e.msgs)
		}
		if n > 0 {
			size++
		}
		size += len(kb) + 1 + vl
		n++
	}
	out := make([]byte, 0, size)
	out = append(out, '{')
	n = 0
	for _, k := range e.keys {
		v, ok := e.fields[k]
		if !ok {
			continue
		}
		if n > 0 {
			out = append(out, ',')
		}
		out = append(out, keys[n]...)
		out = append(out, ':')
		if e.msgsSet && k == e.msgKey {
			out = appendMsgsArray(out, e.msgs)
		} else {
			out = append(out, v...)
		}
		n++
	}
	out = append(out, '}')
	e.out = out
	return e.out
}

// msgsArrayLen is the length of the JSON array holding m.
func msgsArrayLen(m []json.RawMessage) int {
	n := 2
	for i, el := range m {
		if i > 0 {
			n++
		}
		n += len(el)
	}
	return n
}

// appendMsgsArray appends m as a JSON array.
func appendMsgsArray(dst []byte, m []json.RawMessage) []byte {
	dst = append(dst, '[')
	for i, el := range m {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, el...)
	}
	return append(dst, ']')
}

// touch marks the body dirty and drops state derived from the old value.
func (e *reqEnvelope) touch(key string) {
	e.dirty = true
	e.out = nil
	if key == e.msgKey {
		e.msgs, e.msgsReady, e.msgsSet = nil, false, false
	}
}

// skipJSONSpace returns the index of the first non-whitespace byte at or after i.
func skipJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

// scanJSONString returns the index just past the string starting at b[i]
// (which must be '"'), or -1.
func scanJSONString(b []byte, i int) int {
	if i >= len(b) || b[i] != '"' {
		return -1
	}
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return -1
}

// scanJSONValue returns the index just past the value starting at b[i], or -1.
// The input is already known to be valid JSON, so only the extent is needed.
func scanJSONValue(b []byte, i int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		return scanJSONString(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				j = scanJSONString(b, j) - 1
				if j < 0 {
					return -1
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return -1
	default:
		j := i
		for j < len(b) {
			switch b[j] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return j
			}
			j++
		}
		return j
	}
}

// unquoteJSONString decodes a JSON string token. Plain keys are returned
// without an allocation beyond the string itself.
func unquoteJSONString(tok []byte) (string, error) {
	inner := tok[1 : len(tok)-1]
	if !bytes.ContainsRune(inner, '\\') {
		return string(inner), nil
	}
	var s string
	if err := json.Unmarshal(tok, &s); err != nil {
		return "", err
	}
	return strings.Clone(s), nil
}

// splitJSONArray returns the elements of a valid JSON array as sub-slices.
func splitJSONArray(v []byte) ([]json.RawMessage, error) {
	i := skipJSONSpace(v, 0)
	if i >= len(v) || v[i] != '[' {
		return nil, errors.New("messages is not an array")
	}
	i++
	var out []json.RawMessage
	for {
		i = skipJSONSpace(v, i)
		if i >= len(v) {
			return nil, errNotObject
		}
		if v[i] == ']' {
			return out, nil
		}
		if v[i] == ',' {
			i++
			continue
		}
		end := scanJSONValue(v, i)
		if end < 0 {
			return nil, errNotObject
		}
		out = append(out, v[i:end:end])
		i = end
	}
}

// firstMessage returns the first element of "messages", or of "input" when
// messages is absent, empty or not an array. It is nil when neither has one.
func (e *reqEnvelope) firstMessage() json.RawMessage {
	for _, k := range []string{"messages", "input"} {
		v, ok := e.fields[k]
		if !ok {
			continue
		}
		if elems, err := splitJSONArray(v); err == nil && len(elems) > 0 {
			return elems[0]
		}
	}
	return nil
}

// seedShapeOK reports whether the fields a session seed reads (model as a
// string, messages and input as arrays) have the types a typed decode accepts.
// A null is accepted for any of them.
func (e *reqEnvelope) seedShapeOK() bool {
	okAs := func(key string, want byte) bool {
		raw, ok := e.fields[key]
		return !ok || len(raw) == 0 || raw[0] == 'n' || raw[0] == want
	}
	return okAs("model", '"') && okAs("messages", '[') && okAs("input", '[')
}
