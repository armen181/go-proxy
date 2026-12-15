package proxy

import (
	"net/http"
	"time"
)

// firstByteWriter notes when the forwarded reply first wrote body bytes to
// the client: the request's time to first token (statistics).
type firstByteWriter struct {
	http.ResponseWriter
	first time.Time
}

func (f *firstByteWriter) Write(p []byte) (int, error) {
	if f.first.IsZero() && len(p) > 0 {
		f.first = time.Now()
	}
	return f.ResponseWriter.Write(p)
}

func (f *firstByteWriter) Flush() {
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (f *firstByteWriter) Unwrap() http.ResponseWriter { return f.ResponseWriter }
