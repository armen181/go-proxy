package upstream

import (
	"net"
	"net/http"
	"time"
)

// Transport timeouts shared by every provider client.
//
// Streaming responses can last hours, so no timeout here is a total request
// deadline. The bounds are: how long a peer may stay silent before the reply
// starts (ResponseHeaderTimeout), how long an idle connection is kept, and how
// quickly a dead TCP/TLS/HTTP-2 peer is detected while a body is open.
const (
	// providerHeaderTimeout bounds the wait for response headers. Large prompts
	// and reasoning models can take minutes before the first byte, so this is
	// generous. Once headers arrive, the body is governed by the HTTP/2 ping
	// checks below and by the client's own context, never by this value.
	providerHeaderTimeout = 600 * time.Second
	dialTimeout           = 10 * time.Second
	dialKeepAlive         = 30 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	idleConnTimeout       = 90 * time.Second
	// h2SendPingTimeout: after this much silence on an HTTP/2 connection the
	// transport sends a PING. The peer answers PINGs in its protocol layer even
	// while a handler is still generating, so a slow-thinking stream is not cut.
	h2SendPingTimeout = 30 * time.Second
	// h2PingTimeout: a connection whose PING goes unanswered this long is
	// closed, so a dead connection after sleep fails fast instead of hanging.
	h2PingTimeout = 15 * time.Second
)

// NewTransport returns the transport used by every upstream client. It starts
// from http.DefaultTransport (environment proxies, connection pooling) and adds
// the dial, TLS, idle and HTTP/2 health timeouts described above.
func NewTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: dialKeepAlive}).DialContext
	tr.TLSHandshakeTimeout = tlsHandshakeTimeout
	tr.IdleConnTimeout = idleConnTimeout
	tr.ResponseHeaderTimeout = providerHeaderTimeout
	tr.ForceAttemptHTTP2 = true
	tr.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: h2SendPingTimeout,
		PingTimeout:     h2PingTimeout,
	}
	return tr
}
