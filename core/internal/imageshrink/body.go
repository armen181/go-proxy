package imageshrink

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"sort"
	"sync"
)

// Stats reports what RewriteBody changed.
type Stats struct {
	Images      int   // images replaced by a smaller version
	BytesBefore int64 // decoded size of those images before
	BytesAfter  int64 // decoded size after
}

// Saved is the number of image bytes removed.
func (s Stats) Saved() int64 { return s.BytesBefore - s.BytesAfter }

// maxDepth bounds the nesting the walker follows, so a hostile body cannot
// exhaust the stack.
const maxDepth = 256

// RewriteBody returns body with every base64 image it can shrink replaced by
// the smaller JPEG. Image parts are found at any depth:
//
//   - chat: {"type":"image_url","image_url":{"url":"data:..."}} and
//     {"type":"image_url","image_url":"data:..."}
//   - responses: {"type":"input_image","image_url":"data:..."} (and the object form)
//   - anthropic: {"type":"image","source":{"type":"base64","media_type":...,"data":...}}
//
// Only the image strings (and the media type of an Anthropic source) change.
// Every other byte of the body stays as it was received. Remote URLs are never
// fetched. Level "" (off), a body without base64 images, or invalid JSON
// returns body itself. The error is only the context's error.
func RewriteBody(ctx context.Context, body []byte, level string, c *Cache) ([]byte, Stats, error) {
	if !ValidLevel(level) || c == nil {
		return body, Stats{}, nil
	}
	// Cheap gate: no base64 at all means no image to find.
	if !bytes.Contains(body, []byte("base64")) {
		return body, Stats{}, nil
	}
	// The walker checks the structure as it goes; a body it cannot parse, or
	// with bytes after the top-level value, is left alone.
	w := &walker{b: body}
	end, _, _, ok := w.value(0, 0)
	if !ok || skipSpace(body, end) != len(body) || body[skipSpace(body, 0)] != '{' {
		return body, Stats{}, nil
	}
	if len(w.sites) == 0 {
		return body, Stats{}, nil
	}

	type result struct {
		edits []edit
		in    int64
		out   int64
		err   error
	}
	results := make([]result, len(w.sites))
	var wg sync.WaitGroup
	for i := range w.sites {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := w.sites[i]
			raw, ok := s.input(body)
			if !ok {
				return
			}
			out, err := c.Shrink(ctx, raw, level)
			if err != nil {
				results[i].err = err
				return
			}
			if out == nil {
				return
			}
			enc := base64.StdEncoding.EncodeToString(out)
			ed := []edit{}
			if s.dataURL {
				ed = append(ed, edit{s.start, s.end, []byte(`"data:image/jpeg;base64,` + enc + `"`)})
			} else {
				ed = append(ed, edit{s.start, s.end, []byte(`"` + enc + `"`)})
				ed = append(ed, edit{s.mediaStart, s.mediaEnd, []byte(`"image/jpeg"`)})
			}
			results[i] = result{edits: ed, in: int64(len(raw)), out: int64(len(out))}
		}(i)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return body, Stats{}, err
	}

	var st Stats
	var edits []edit
	for _, r := range results {
		if r.err != nil {
			return body, Stats{}, r.err
		}
		if r.edits == nil {
			continue
		}
		st.Images++
		st.BytesBefore += r.in
		st.BytesAfter += r.out
		edits = append(edits, r.edits...)
	}
	if st.Images == 0 {
		return body, Stats{}, nil
	}
	return splice(body, edits), st, nil
}

// edit replaces body[start:end] with repl.
type edit struct {
	start, end int
	repl       []byte
}

// splice applies non-overlapping edits in document order.
func splice(body []byte, edits []edit) []byte {
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	out := make([]byte, 0, len(body))
	pos := 0
	for _, e := range edits {
		out = append(out, body[pos:e.start]...)
		out = append(out, e.repl...)
		pos = e.end
	}
	return append(out, body[pos:]...)
}

// site is one image found in the body.
type site struct {
	dataURL bool
	// start/end: the JSON string token of the data URL (dataURL) or of the
	// base64 data (anthropic).
	start, end int
	// mediaStart/mediaEnd: the media_type string token (anthropic only).
	mediaStart, mediaEnd int
}

// input returns the decoded image bytes of the site, or false when the value
// is not base64 image data.
func (s site) input(body []byte) ([]byte, bool) {
	inner, ok := stringContent(body[s.start:s.end])
	if !ok {
		return nil, false
	}
	if s.dataURL {
		const prefix = "data:image/"
		const marker = ";base64,"
		i := bytes.Index(inner, []byte(marker))
		if !bytes.HasPrefix(inner, []byte(prefix)) || i < 0 {
			return nil, false
		}
		inner = inner[i+len(marker):]
	}
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(inner)))
	n, err := base64.StdEncoding.Decode(raw, inner)
	if err != nil {
		return nil, false
	}
	return raw[:n], true
}

// stringContent returns the bytes between the quotes of a JSON string token.
// A token with escapes is decoded first, so the result is always the text.
func stringContent(tok []byte) ([]byte, bool) {
	if len(tok) < 2 {
		return nil, false
	}
	if bytes.IndexByte(tok, '\\') < 0 {
		return tok[1 : len(tok)-1], true
	}
	var str string
	if json.Unmarshal(tok, &str) != nil {
		return nil, false
	}
	return []byte(str), true
}

// member is one key/value of a JSON object; sub holds the members when the
// value is itself an object.
type member struct {
	key      string
	vs, ve   int
	sub      []member
	isObject bool
	isString bool
}

// walker scans the body once, records the image sites, and keeps the byte
// offsets of every value. The body is valid JSON (checked by the caller).
type walker struct {
	b     []byte
	sites []site
}

// value scans the JSON value at i and returns the end offset and, for an
// object, its members. A malformed value stops the scan (returns ok false).
func (w *walker) value(i, depth int) (end int, members []member, isObj bool, ok bool) {
	b := w.b
	i = skipSpace(b, i)
	if i >= len(b) || depth > maxDepth {
		return 0, nil, false, false
	}
	switch b[i] {
	case '{':
		e, ms, ok := w.object(i, depth)
		return e, ms, true, ok
	case '[':
		e, ok := w.array(i, depth)
		return e, nil, false, ok
	case '"':
		e := stringEnd(b, i)
		return e, nil, false, e > 0
	default:
		j := i
		for j < len(b) && !isDelim(b[j]) {
			j++
		}
		return j, nil, false, j > i
	}
}

func (w *walker) object(i, depth int) (int, []member, bool) {
	b := w.b
	i++ // '{'
	var ms []member
	i = skipSpace(b, i)
	if i < len(b) && b[i] == '}' {
		return i + 1, ms, true
	}
	for {
		i = skipSpace(b, i)
		if i >= len(b) || b[i] != '"' {
			return 0, nil, false
		}
		ke := stringEnd(b, i)
		if ke <= 0 {
			return 0, nil, false
		}
		var key string
		if json.Unmarshal(b[i:ke], &key) != nil {
			return 0, nil, false
		}
		i = skipSpace(b, ke)
		if i >= len(b) || b[i] != ':' {
			return 0, nil, false
		}
		i = skipSpace(b, i+1)
		vs := i
		ve, sub, isObj, ok := w.value(i, depth+1)
		if !ok {
			return 0, nil, false
		}
		m := member{key: key, vs: vs, ve: ve, sub: sub, isObject: isObj}
		if b[vs] == '"' {
			m.isString = true
		}
		ms = append(ms, m)
		i = skipSpace(b, ve)
		if i >= len(b) {
			return 0, nil, false
		}
		if b[i] == ',' {
			i++
			continue
		}
		if b[i] == '}' {
			i++
			break
		}
		return 0, nil, false
	}
	w.imagePart(ms)
	return i, ms, true
}

func (w *walker) array(i, depth int) (int, bool) {
	b := w.b
	i++ // '['
	i = skipSpace(b, i)
	if i < len(b) && b[i] == ']' {
		return i + 1, true
	}
	for {
		e, _, _, ok := w.value(i, depth+1)
		if !ok {
			return 0, false
		}
		i = skipSpace(b, e)
		if i >= len(b) {
			return 0, false
		}
		if b[i] == ',' {
			i = skipSpace(b, i+1)
			continue
		}
		if b[i] == ']' {
			return i + 1, true
		}
		return 0, false
	}
}

// imagePart records the site when the object (given as its members) is an
// image part in one of the covered shapes.
func (w *walker) imagePart(ms []member) {
	typ := ""
	if m := find(ms, "type"); m != nil && m.isString {
		typ = w.str(m)
	}
	switch typ {
	case "image_url", "input_image":
		m := find(ms, "image_url")
		if m == nil {
			return
		}
		if m.isString {
			w.addDataURL(m)
		} else if m.isObject {
			if u := find(m.sub, "url"); u != nil && u.isString {
				w.addDataURL(u)
			}
		}
	case "image":
		src := find(ms, "source")
		if src == nil || !src.isObject {
			return
		}
		if t := find(src.sub, "type"); t == nil || !t.isString || w.str(t) != "base64" {
			return
		}
		media := find(src.sub, "media_type")
		data := find(src.sub, "data")
		if media == nil || data == nil || !media.isString || !data.isString {
			return
		}
		w.sites = append(w.sites, site{start: data.vs, end: data.ve, mediaStart: media.vs, mediaEnd: media.ve})
	}
}

func (w *walker) addDataURL(m *member) {
	inner, ok := stringContent(w.b[m.vs:m.ve])
	if !ok || !bytes.HasPrefix(inner, []byte("data:image/")) {
		return
	}
	w.sites = append(w.sites, site{dataURL: true, start: m.vs, end: m.ve})
}

// str decodes a string member (a JSON string token).
func (w *walker) str(m *member) string {
	var s string
	if json.Unmarshal(w.b[m.vs:m.ve], &s) != nil {
		return ""
	}
	return s
}

func find(ms []member, key string) *member {
	for i := range ms {
		if ms[i].key == key {
			return &ms[i]
		}
	}
	return nil
}

func skipSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// stringEnd returns the offset just after the string token starting at i (the
// opening quote), or -1 when it is not closed.
func stringEnd(b []byte, i int) int {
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

func isDelim(c byte) bool {
	switch c {
	case ',', ']', '}', ' ', '\t', '\n', '\r':
		return true
	}
	return false
}
