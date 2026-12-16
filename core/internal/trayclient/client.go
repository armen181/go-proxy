// Package trayclient follows a GoProxy daemon's /api/events stream with a
// device token and hands each event to a callback. It has no cgo and no
// desktop code, so the tray program can use it and tests can run anywhere.
//
// Credentials: the device token travels only in the Authorization header of
// POST /api/auth/sse-ticket. The stream itself is opened with the one-time
// ticket in ?ticket=, as the web UI does, and the token is never logged.
package trayclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

const (
	defaultMinBackoff        = time.Second
	defaultMaxBackoff        = time.Minute
	defaultUnauthorizedRetry = time.Minute
	maxRedirects             = 3
	maxLineBytes             = 16 << 20
)

// Options configures Run.
type Options struct {
	// URL is the daemon's admin base URL, for example http://localhost:4881.
	URL string
	// Token is a device API token (Settings > API tokens). Never logged.
	Token string
	// Handle receives every event the device token may see, in order.
	Handle func(proxy.Event)
	// Logf receives progress lines. Nil means the standard logger. Lines never
	// contain the token, the ticket or the full URL.
	Logf func(format string, args ...any)
	// MinBackoff, MaxBackoff and UnauthorizedRetry default to 1 s, 60 s and
	// one minute. Tests shorten them.
	MinBackoff        time.Duration
	MaxBackoff        time.Duration
	UnauthorizedRetry time.Duration
}

var errUnauthorized = errors.New("device token rejected (401)")

// Run keeps one event stream open until ctx ends, reconnecting with backoff.
// It returns ctx.Err() on cancel, or an error for a bad URL or empty token.
func Run(ctx context.Context, o Options) error {
	base, err := parseBase(o.URL)
	if err != nil {
		return err
	}
	if o.Token == "" {
		return errors.New("trayclient: empty device token")
	}
	if o.Handle == nil {
		o.Handle = func(proxy.Event) {}
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = defaultMinBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = defaultMaxBackoff
	}
	if o.UnauthorizedRetry <= 0 {
		o.UnauthorizedRetry = defaultUnauthorizedRetry
	}
	c := &client{base: base, o: o, http: newHTTPClient()}

	backoff := o.MinBackoff
	unauthLogged := false
	for {
		streamed, err := c.once(ctx)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if streamed {
			backoff = o.MinBackoff
			unauthLogged = false
		}
		wait := backoff
		switch {
		case errors.Is(err, errUnauthorized):
			// The token was removed or changed. Retrying fast would only
			// hammer the daemon, so log once and check once a minute.
			if !unauthLogged {
				o.Logf("tray: GoProxy rejected the device token (401); it may have been removed. Retrying once a minute.")
				unauthLogged = true
			}
			wait = o.UnauthorizedRetry
		default:
			if err != nil {
				o.Logf("tray: event stream: %v; reconnecting in %s", err, wait)
			}
			backoff = nextBackoff(backoff, o.MaxBackoff)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// nextBackoff doubles d and caps it at max.
func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		return max
	}
	return d
}

// ReadToken reads a device token from a file that must be mode 0600 (no
// group or other permission bits). The token is trimmed of surrounding space.
func ReadToken(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("token file %s must be mode 0600 (chmod 600 %s)", path, path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return tok, nil
}

func parseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("trayclient: URL must be http(s)://host:port, got %q", raw)
	}
	return u, nil
}

// newHTTPClient refuses redirects to another host, so a device token cannot
// be sent to a host the user did not name. Same-host redirects are followed.
func newHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				return errors.New("redirect to another host refused")
			}
			return nil
		},
	}
}

type client struct {
	base *url.URL
	o    Options
	http *http.Client
}

// once opens one ticket and one stream. streamed is true once the daemon's
// initial state event arrived, so the caller can reset the backoff.
func (c *client) once(ctx context.Context) (streamed bool, err error) {
	ticket, err := c.ticket(ctx)
	if err != nil {
		return false, err
	}
	u := c.base.ResolveReference(&url.URL{Path: "/api/events", RawQuery: "ticket=" + url.QueryEscape(ticket)})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return false, safeErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("events: HTTP %d", resp.StatusCode)
	}
	return c.read(resp.Body)
}

func (c *client) ticket(ctx context.Context) (string, error) {
	u := c.base.ResolveReference(&url.URL{Path: "/api/auth/sse-ticket"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.o.Token)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", safeErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", errUnauthorized
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("ticket: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil || out.Ticket == "" {
		return "", errors.New("ticket: bad response")
	}
	return out.Ticket, nil
}

// read parses the SSE body. Only events the daemon sends are handled; the
// state snapshot and keepalive comments are not passed on.
func (c *client) read(body io.Reader) (streamed bool, err error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), maxLineBytes)
	var event string
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if event != "" {
				if event == "state" {
					streamed = true
				} else if data.Len() > 0 {
					var ev proxy.Event
					if json.Unmarshal([]byte(data.String()), &ev) == nil {
						c.o.Handle(ev)
					}
				}
			}
			event = ""
			data.Reset()
		case strings.HasPrefix(line, ":"):
			// keepalive comment
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := sc.Err(); err != nil {
		return streamed, safeErr(err)
	}
	return streamed, errors.New("stream ended")
}

// safeErr drops the *url.Error wrapper, which carries the request URL and
// with it the one-time ticket.
func safeErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
