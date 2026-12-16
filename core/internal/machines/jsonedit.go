package machines

import (
	"bytes"
	"encoding/json"
	"errors"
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
