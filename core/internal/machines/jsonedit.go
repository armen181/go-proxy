package machines

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
)

var errNotObject = errors.New("JSON value is not an object")

// jsonMember is one member of an object. All offsets index into the whole
// document: keyStart is the opening quote of the key, and [valStart, valEnd)
// is the value.
type jsonMember struct {
	key                        string
	keyStart, valStart, valEnd int
}

// scanObject reads the object whose '{' is at raw[start]. It returns its
// members and the offset just after its closing '}'.
func scanObject(raw []byte, start int) ([]jsonMember, int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw[start:]))
	tok, err := dec.Token()
	if err != nil {
		return nil, 0, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, 0, errNotObject
	}
	var members []jsonMember
	prev := start + int(dec.InputOffset())
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, 0, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, 0, errNotObject
		}
		keyEnd := start + int(dec.InputOffset())
		// Between the previous value and this key there is only whitespace
		// and one comma, so the first quote is the key's opening quote.
		keyStart := prev + bytes.IndexByte(raw[prev:keyEnd], '"')
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, 0, err
		}
		valEnd := start + int(dec.InputOffset())
		members = append(members, jsonMember{
			key:      key,
			keyStart: keyStart,
			valStart: valEnd - len(val),
			valEnd:   valEnd,
		})
		prev = valEnd
	}
	if _, err := dec.Token(); err != nil {
		return nil, 0, err
	}
	return members, start + int(dec.InputOffset()), nil
}

// RemoveJSONMember removes the member named by the last path element from the
// object at the earlier path elements. It splices the bytes: the member, its key
// and one neighbouring comma are cut, and every other byte is kept as it was.
// When the member is absent, it returns raw unchanged with removed false.
// Invalid JSON is an error.
func RemoveJSONMember(raw []byte, path ...string) (out []byte, removed bool, err error) {
	if len(path) == 0 {
		return raw, false, errors.New("empty JSON path")
	}
	if !json.Valid(raw) {
		return raw, false, errors.New("invalid JSON")
	}
	start := bytes.IndexFunc(raw, func(r rune) bool { return r != ' ' && r != '\t' && r != '\r' && r != '\n' })
	if start < 0 || raw[start] != '{' {
		return raw, false, errNotObject
	}
	for _, key := range path[:len(path)-1] {
		members, _, err := scanObject(raw, start)
		if err != nil {
			return raw, false, err
		}
		i := slices.IndexFunc(members, func(m jsonMember) bool { return m.key == key })
		if i < 0 || raw[members[i].valStart] != '{' {
			return raw, false, nil
		}
		start = members[i].valStart
	}
	last := path[len(path)-1]
	members, objEnd, err := scanObject(raw, start)
	if err != nil {
		return raw, false, err
	}
	i := slices.IndexFunc(members, func(m jsonMember) bool { return m.key == last })
	if i < 0 {
		return raw, false, nil
	}
	m := members[i]
	var cutStart, cutEnd int
	switch {
	case len(members) == 1:
		// Keep the braces only: "{ ... }" becomes "{}".
		cutStart, cutEnd = start+1, objEnd-1
	case i < len(members)-1:
		// Cut the member and the comma after it, up to the next key.
		cutStart, cutEnd = m.keyStart, members[i+1].keyStart
	default:
		// Last member: cut the comma before it, through its value.
		cutStart, cutEnd = members[i-1].valEnd, m.valEnd
	}
	out = make([]byte, 0, len(raw)-(cutEnd-cutStart))
	out = append(out, raw[:cutStart]...)
	out = append(out, raw[cutEnd:]...)
	return out, true, nil
}

// GoproxyModelIDs returns the sorted, unique model ids under provider.goproxy.models.
// With jsonc, // and /* */ comments outside strings are removed first. The input is
// only read. Any parse problem, or no ids, gives nil.
func GoproxyModelIDs(raw []byte, jsonc bool) []string {
	if jsonc {
		raw = stripJSONComments(raw)
	}
	var doc struct {
		Provider map[string]struct {
			Models map[string]json.RawMessage `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	p, ok := doc.Provider["goproxy"]
	if !ok || len(p.Models) == 0 {
		return nil
	}
	ids := make([]string, 0, len(p.Models))
	for id := range p.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ids = slices.Compact(ids)
	return ids
}

// stripJSONComments removes // and /* */ comments that are outside strings.
// A line comment keeps its newline, and a block comment becomes one space.
func stripJSONComments(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			out = append(out, c)
			switch {
			case c == '\\' && i+1 < len(raw):
				i++
				out = append(out, raw[i])
			case c == '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
			out = append(out, c)
		case c == '/' && i+1 < len(raw) && raw[i+1] == '/':
			for i+1 < len(raw) && raw[i+1] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(raw) && raw[i+1] == '*':
			end := bytes.Index(raw[i+2:], []byte("*/"))
			if end < 0 {
				return out
			}
			out = append(out, ' ')
			i = i + 2 + end + 1
		default:
			out = append(out, c)
		}
	}
	return out
}

// maskJSONC returns raw with comments and trailing commas replaced by spaces.
// The length and every other byte stay the same, so an offset found in the
// result points at the same place in raw.
func maskJSONC(raw []byte) []byte {
	out := bytes.Clone(raw)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	comma := -1 // the last comma with only blanks after it
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			comma = -1
			for i++; i < len(raw) && raw[i] != '"'; i++ {
				if raw[i] == '\\' {
					i++
				}
			}
		case bytes.HasPrefix(raw[i:], []byte("//")):
			end := len(raw)
			if n := bytes.IndexByte(raw[i:], '\n'); n >= 0 {
				end = i + n
			}
			blank(i, end)
			i = end - 1
		case bytes.HasPrefix(raw[i:], []byte("/*")):
			end := len(raw)
			if n := bytes.Index(raw[i+2:], []byte("*/")); n >= 0 {
				end = i + 2 + n + 2
			}
			blank(i, end)
			i = end - 1
		case c == ',':
			comma = i
		case (c == '}' || c == ']') && comma >= 0:
			out[comma] = ' '
			comma = -1
		case c != ' ' && c != '\t' && c != '\r' && c != '\n':
			comma = -1
		}
	}
	return out
}

// SetJSONString sets a top-level member of a JSON object, with or without
// comments, to a string. Only that value changes (or one line is added at the
// top); everything else is kept byte for byte. changed is false when the
// member already has the value.
func SetJSONString(raw []byte, key, value string) (out []byte, changed bool, err error) {
	doc := maskJSONC(raw)
	if !json.Valid(doc) {
		return raw, false, errors.New("invalid JSON")
	}
	start := bytes.IndexByte(doc, '{')
	if start < 0 || len(bytes.TrimSpace(doc[:start])) > 0 {
		return raw, false, errNotObject
	}
	members, _, err := scanObject(doc, start)
	if err != nil {
		return raw, false, err
	}
	val, err := json.Marshal(value)
	if err != nil {
		return raw, false, err
	}
	splice := func(from, to int, with string) []byte {
		return slices.Concat(raw[:from], []byte(with), raw[to:])
	}
	// The last one wins when a key is repeated, so change that one.
	for _, m := range slices.Backward(members) {
		if m.key == key {
			if bytes.Equal(raw[m.valStart:m.valEnd], val) {
				return raw, false, nil
			}
			return splice(m.valStart, m.valEnd, string(val)), true, nil
		}
	}
	name, err := json.Marshal(key)
	if err != nil {
		return raw, false, err
	}
	line := "\n  " + string(name) + ": " + string(val)
	if len(members) > 0 {
		return splice(start+1, start+1, line+","), true, nil
	}
	if bytes.HasPrefix(bytes.TrimLeft(raw[start+1:], " \t\r"), []byte("}")) {
		line += "\n"
	}
	return splice(start+1, start+1, line), true, nil
}

// SetJSONValue sets the member named by path (objects on the way are created
// when missing) to the JSON value, in a JSON object with or without comments.
// Only that value changes, or one member is added at the top of the innermost
// object that exists; every other byte is kept as it was. changed is false when
// the member already holds exactly these bytes. A member on the way that is not
// an object is an error.
func SetJSONValue(raw, value []byte, path ...string) (out []byte, changed bool, err error) {
	if len(path) == 0 {
		return raw, false, errors.New("empty JSON path")
	}
	if !json.Valid(value) {
		return raw, false, errors.New("invalid JSON value")
	}
	doc := maskJSONC(raw)
	if !json.Valid(doc) {
		return raw, false, errors.New("invalid JSON")
	}
	start := bytes.IndexByte(doc, '{')
	if start < 0 || len(bytes.TrimSpace(doc[:start])) > 0 {
		return raw, false, errNotObject
	}
	splice := func(from, to int, with []byte) []byte {
		return slices.Concat(raw[:from], with, raw[to:])
	}
	for i, key := range path {
		members, _, err := scanObject(doc, start)
		if err != nil {
			return raw, false, err
		}
		// The last one wins when a key is repeated, so change that one.
		idx := -1
		for j := len(members) - 1; j >= 0; j-- {
			if members[j].key == key {
				idx = j
				break
			}
		}
		if idx < 0 {
			member, err := nestedMember(path[i:], value)
			if err != nil {
				return raw, false, err
			}
			line := "\n  " + member
			if len(members) > 0 {
				return splice(start+1, start+1, []byte(line+",")), true, nil
			}
			if bytes.HasPrefix(bytes.TrimLeft(raw[start+1:], " \t\r"), []byte("}")) {
				line += "\n"
			}
			return splice(start+1, start+1, []byte(line)), true, nil
		}
		m := members[idx]
		if i == len(path)-1 {
			if bytes.Equal(raw[m.valStart:m.valEnd], value) {
				return raw, false, nil
			}
			return splice(m.valStart, m.valEnd, value), true, nil
		}
		if doc[m.valStart] != '{' {
			return raw, false, fmt.Errorf("%q is not an object", key)
		}
		start = m.valStart
	}
	return raw, false, nil
}

// nestedMember renders `"a": {"b": {"c": value}}` for the path a, b, c.
func nestedMember(path []string, value []byte) (string, error) {
	inner := string(value)
	for k := len(path) - 1; k >= 1; k-- {
		name, err := json.Marshal(path[k])
		if err != nil {
			return "", err
		}
		inner = "{" + string(name) + ": " + inner + "}"
	}
	name, err := json.Marshal(path[0])
	if err != nil {
		return "", err
	}
	return string(name) + ": " + inner, nil
}

// hasJSONKey reports whether a JSON object, with or without comments, has the
// top-level member key.
func hasJSONKey(raw []byte, key string) bool {
	var doc map[string]json.RawMessage
	if json.Unmarshal(maskJSONC(raw), &doc) != nil {
		return false
	}
	_, ok := doc[key]
	return ok
}
