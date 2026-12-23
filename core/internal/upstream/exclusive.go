package upstream

import (
	"io"
	"net/http"
	"sync"
)

// ExclusiveTransport sends every request on a connection that no other
// in-flight request uses.
//
// Over HTTP/2 a plain transport multiplexes all parallel requests to a host on
// one connection. Through Open-Design's front (Cloudflare) parallel uploads on
// one connection crawl: four requests of 0.5 to 0.75 MB took 35 to 63 s to
// upload together, against 4.5 to 15 s each on its own connection, and the
// first word came 3.5 times later (measured 2026-12-21). An agent with a few
// parallel requests (subagents, a title request) hit that on every turn.
//
// Each request takes an idle transport from the pool (or a new one from mk)
// and gives it back when its response body is closed, so the warm connection
// serves the next request. At most maxIdleExclusive transports stay idle.
type ExclusiveTransport struct {
	mk   func() *http.Transport
	mu   sync.Mutex
	idle []*http.Transport
}

// maxIdleExclusive bounds the idle transports kept for reuse.
const maxIdleExclusive = 8

// NewExclusiveTransport builds an ExclusiveTransport whose transports come
// from mk (for example base.Clone).
func NewExclusiveTransport(mk func() *http.Transport) *ExclusiveTransport {
	return &ExclusiveTransport{mk: mk}
}

// RoundTrip implements http.RoundTripper.
func (e *ExclusiveTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr := e.take()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		e.put(tr)
		return nil, err
	}
	resp.Body = &returnOnClose{ReadCloser: resp.Body, done: func() { e.put(tr) }}
	return resp, nil
}

// CloseIdleConnections closes the idle connections of every pooled transport.
func (e *ExclusiveTransport) CloseIdleConnections() {
	e.mu.Lock()
	idle := append([]*http.Transport(nil), e.idle...)
	e.mu.Unlock()
	for _, tr := range idle {
		tr.CloseIdleConnections()
	}
}

func (e *ExclusiveTransport) take() *http.Transport {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := len(e.idle); n > 0 {
		tr := e.idle[n-1]
		e.idle = e.idle[:n-1]
		return tr
	}
	return e.mk()
}

func (e *ExclusiveTransport) put(tr *http.Transport) {
	e.mu.Lock()
	if len(e.idle) < maxIdleExclusive {
		e.idle = append(e.idle, tr)
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()
	tr.CloseIdleConnections()
}

// returnOnClose gives the transport back once, when the body is closed.
type returnOnClose struct {
	io.ReadCloser
	once sync.Once
	done func()
}

func (r *returnOnClose) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(r.done)
	return err
}

// inferenceClient is hc for inference requests, with every in-flight request
// on its own connection (ExclusiveTransport) when hc's transport is a plain
// *http.Transport; otherwise hc itself.
func inferenceClient(hc *http.Client, tr *http.Transport) *http.Client {
	if hc == nil || tr == nil {
		return hc
	}
	c := *hc
	c.Transport = NewExclusiveTransport(tr.Clone)
	return &c
}

// inferenceDo sends req with the inference client, or with the plain client
// when a client was built without one.
func inferenceDo(infer, plain *http.Client, req *http.Request) (*http.Response, error) {
	if infer != nil {
		return infer.Do(req)
	}
	return plain.Do(req)
}
