package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// errEgressUnavailable means an account that must egress through a VPN has no
// usable tunnel. The request is never sent directly. Callers fail over to the
// next account and do not count it as a transport retry.
var errEgressUnavailable = errors.New("egress unavailable")

// egressDialError marks a failed dial to the tunnel endpoint. It satisfies
// errors.Is(err, errEgressUnavailable).
type egressDialError struct{ err error }

func (e egressDialError) Error() string { return e.err.Error() }
func (e egressDialError) Unwrap() error { return e.err }
func (e egressDialError) Is(target error) bool {
	return target == errEgressUnavailable
}

// transportCache holds one *http.Client per tunnel so keep-alive connections
// are reused across requests. Each in-flight request still gets a connection
// of its own (upstream.ExclusiveTransport): parallel uploads sharing one
// HTTP/2 connection crawl. Entries are keyed by account. Creating a client
// for an account evicts that account's older entries, because its tunnel
// moved (new container port or credentials).
type transportCache struct {
	mu sync.Mutex
	m  map[string]cachedClient
}

type cachedClient struct {
	account string
	client  *http.Client
}

// get returns the client stored under key, creating it with mk on first use.
func (c *transportCache) get(account, key string, mk func() *http.Transport) *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]cachedClient)
	}
	if ent, ok := c.m[key]; ok {
		return ent.client
	}
	for k, ent := range c.m {
		if ent.account == account {
			ent.client.CloseIdleConnections()
			delete(c.m, k)
		}
	}
	cl := &http.Client{Transport: upstream.NewExclusiveTransport(mk)}
	c.m[key] = cachedClient{account: account, client: cl}
	return cl
}

// requiresVPN reports whether the account may egress only through a tunnel:
// a per-account VPN is enabled, or the global VPN is on.
func (s *Server) requiresVPN(acct *accounts.Account) bool {
	if acct.VPN != nil && acct.VPN.Enabled {
		return true
	}
	return s.opts.GlobalVPNEnabled != nil && s.opts.GlobalVPNEnabled()
}

// send is the only outbound send for upstream requests (inference and
// replays). Accounts without a VPN use the provider client as before.
// Accounts that require a VPN go through their tunnel or return
// errEgressUnavailable. There is no direct fallback.
func (s *Server) send(req *http.Request, acct *accounts.Account) (*http.Response, error) {
	if !s.requiresVPN(acct) {
		return s.doWithVPN(req, string(acct.Provider))
	}
	if s.opts.VPNProxy != nil {
		if u, ok := s.opts.VPNProxy(acct.ID); ok && u != nil {
			return s.sendViaTunnel(req, acct, u)
		}
	}
	if s.opts.VPNDialAccount != nil {
		if dial := s.opts.VPNDialAccount(acct.ID); dial != nil {
			cl := s.egress.get(acct.ID, "netns", func() *http.Transport {
				tr := upstream.NewTransport()
				tr.Proxy = nil
				tr.DialContext = egressDial(dial)
				return tr
			})
			return doEgress(cl, req, acct, "netns")
		}
	}
	return nil, fmt.Errorf("%w: account %s requires a VPN but its tunnel is not connected", errEgressUnavailable, acct.ID)
}

// sendViaTunnel sends through the account's Docker tunnel proxy.
func (s *Server) sendViaTunnel(req *http.Request, acct *accounts.Account, u *url.URL) (*http.Response, error) {
	cl := s.egress.get(acct.ID, u.String(), func() *http.Transport {
		tr := upstream.NewTransport()
		tr.Proxy = http.ProxyURL(u)
		tr.DialContext = egressDial(tr.DialContext)
		return tr
	})
	return doEgress(cl, req, acct, vpn.RedactURL(u))
}

// doEgress runs req on a tunnel client. Failures that mean the tunnel
// refused or could not be reached become errEgressUnavailable. Context
// cancellation and upstream timeouts pass through unchanged.
func doEgress(cl *http.Client, req *http.Request, acct *accounts.Account, via string) (*http.Response, error) {
	resp, err := cl.Do(req)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, err
	}
	if errors.Is(err, errEgressUnavailable) || strings.Contains(err.Error(), "proxyconnect") {
		return nil, fmt.Errorf("%w: account %s: tunnel %s refused the connection: %v", errEgressUnavailable, acct.ID, via, err)
	}
	return nil, err
}

// egressDial wraps a tunnel dialer so a failed dial is reported as an egress
// failure. Context cancellation is not wrapped.
func egressDial(base func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := base(ctx, network, addr)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			return nil, egressDialError{err: err}
		}
		return c, nil
	}
}

// doWithVPN dispatches via provider dial (deprecated per-provider path).
// Kept for backward compat; doWithVPNForAccount is the preferred entry.
func (s *Server) doWithVPN(req *http.Request, provider string) (*http.Response, error) {
	// Honor VPNDial provider fallback if configured (e.g. tests or legacy).
	if s.opts.VPNDial != nil {
		if dialFn := s.opts.VPNDial(provider); dialFn != nil {
			var baseTr *http.Transport
			isCommand := provider == string(config.ProviderCommandCode)
			isOpenDesign := provider == string(config.ProviderOpenDesign)
			if isCommand && s.opts.Command != nil {
				baseTr = s.opts.Command.Transport()
			} else if isOpenDesign && s.opts.OpenDesign != nil {
				baseTr = s.opts.OpenDesign.Transport()
			} else if s.opts.Client != nil {
				baseTr = s.opts.Client.Transport()
			}
			if baseTr != nil {
				tr := baseTr.Clone()
				tr.DialContext = dialFn
				cli := &http.Client{Transport: tr}
				return cli.Do(req)
			}
		}
	}
	if provider == string(config.ProviderCommandCode) && s.opts.Command != nil {
		return s.opts.Command.Do(req)
	}
	if provider == string(config.ProviderOpenDesign) && s.opts.OpenDesign != nil {
		return s.opts.OpenDesign.Do(req)
	}
	if s.opts.Client != nil {
		return s.opts.Client.Do(req)
	}
	return nil, fmt.Errorf("no upstream client for provider %q", provider)
}
