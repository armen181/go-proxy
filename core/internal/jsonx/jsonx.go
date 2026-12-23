// Package jsonx encodes request bodies.
package jsonx

import (
	"bytes"
	"encoding/json"
)

// Marshal is json.Marshal without the escaping for HTML pages: it writes each
// < > & as six characters, and a history of source code would take far longer
// to upload.
func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
