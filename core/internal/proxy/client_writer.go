package proxy

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

var (
	// clientStallMax is how long one write waits for a client that keeps its
	// connection but does not read (a suspended program, a sleeping laptop).
	clientStallMax = 5 * time.Minute
	// cancelledWriteMax is the same once the request was cancelled: enough to
	// tell a client that does read.
	cancelledWriteMax = 2 * time.Second
	// errorBodyWait is how long the body of a provider's error may take.
	errorBodyWait = 10 * time.Second
)

// clientWriter gives every write to the client a time limit. Without one, a
// client that stops reading would hold its request, and the account, for good,
// and Cancel could not end it: it waits inside the write.
type clientWriter struct {
	http.ResponseWriter
	rc *http.ResponseController

	mu        sync.Mutex
	cancelled bool
}

// limitWrites wraps w until the request's context is done. The server takes
// the limit away again before the connection's next request.
func limitWrites(ctx context.Context, w http.ResponseWriter) (cw *clientWriter, stop func() bool) {
	cw = &clientWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
	return cw, context.AfterFunc(ctx, func() {
		cw.mu.Lock()
		defer cw.mu.Unlock()
		cw.cancelled = true
		_ = cw.rc.SetWriteDeadline(time.Now().Add(cancelledWriteMax))
	})
}

// limit starts the time of the next write. An error means that the writer has
// no deadlines (a replay into memory).
func (c *clientWriter) limit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cancelled {
		_ = c.rc.SetWriteDeadline(time.Now().Add(clientStallMax))
	}
}

func (c *clientWriter) Write(p []byte) (int, error) {
	c.limit()
	return c.ResponseWriter.Write(p)
}

func (c *clientWriter) Flush() {
	c.limit()
	_ = c.rc.Flush()
}

func (c *clientWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// readErrorBody reads and closes the body of a provider's error answer. One
// that stalls is cut off after errorBodyWait: the status and what arrived are
// enough to go on with.
func readErrorBody(resp *http.Response) []byte {
	t := time.AfterFunc(errorBodyWait, func() { _ = resp.Body.Close() })
	defer t.Stop()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return body
}
