package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// attemptVerdict is the classification of one failed upstream attempt. Its
// flags are independent: one error can be several things at once (an
// Open-Design plan gate that also says "quota exhausted" is both). The
// failover loop reads them in a fixed order, so a flag that is set but
// not acted on (for example PlanGatedOD with no further candidate) falls
// through to the next check exactly as before.
type attemptVerdict struct {
	// PlanGatedOD: the Open-Design per-model plan gate. Fails over without
	// benching the account (Task 18).
	PlanGatedOD bool
	// Limit: the account is out of quota or rate-limited (benched).
	Limit upstream.LimitKind
	// ModelNotFound: this provider does not carry the model. A fallback
	// provider answering this is skipped without a bench.
	ModelNotFound bool
	// Auth: the upstream rejected the account key (401 / AuthError).
	Auth bool
	// CommandPlanGated: the Command Code gateway's plan-gate answer.
	CommandPlanGated bool
	// ServerError: any 5xx status (the generic retry budget applies).
	ServerError bool
}

// classifyAttempt parses a pre-stream error response for the provider that
// served it and classifies it. It is pure: it has no side effects. The
// caller still owns the side effects (the Command Code entitlement memory,
// benching, invalidation, events).
func classifyAttempt(kind config.ProviderKind, resp *http.Response, errBody []byte) (attemptVerdict, *upstream.Error) {
	b := backendFor(kind)
	uerr := b.Classify(resp, errBody)
	gate := b.PlanGate(uerr)
	return attemptVerdict{
		PlanGatedOD:      gate == gateOpenDesignModel,
		Limit:            upstream.ClassifyLimit(uerr),
		ModelNotFound:    upstream.IsModelNotFound(uerr),
		Auth:             uerr.IsAuthError(),
		CommandPlanGated: gate == gateCommandEntitlement,
		ServerError:      resp.StatusCode >= http.StatusInternalServerError || upstream.IsTransientUpstream(uerr),
	}, uerr
}

// retryClassMax is the max extra attempts per PROVIDER for the generic
// 5xx / network-failure class (Section 5.2: "up to 2 extra attempts"). After
// 1+retryClassMax such failures a provider's remaining accounts are skipped
// for this request (they usually share the outage), but the request moves on
// to the next provider instead of stopping.
const retryClassMax = 2

// forwardRequest is one client request as the failover chain sends it.
type forwardRequest struct {
	body         []byte
	path, method string
	style        upstream.AuthStyle
	model        string
	// home is the provider the request is pinned to ("" for none).
	home config.ProviderKind
	// candidates are the accounts to try, in order.
	candidates []string
	streaming  bool
	// translatedToChat: the client speaks Responses, the request was converted
	// to chat. translatedToResponses: the other way round.
	translatedToChat, translatedToResponses bool
	// holdTooLong keeps a "longer than the context window" error back, so the
	// caller can shorten the history and send again.
	holdTooLong bool
	// active and meter follow the request for the Now panel and its record.
	active *activeTrack
	meter  *replyMeter
	// outage lets the request wait for a provider that cannot be reached.
	outage *outageWait

	// Results, kept over several rounds of the same request:

	// sentAt is when the request that was answered was sent, after any peak
	// or quota hold.
	sentAt time.Time
	// tries lists every request to a provider.
	tries []store.RequestTry
	// writeTooLong writes the error held back by holdTooLong. It is nil when
	// there is none.
	writeTooLong func()
}

// forwardWithRetryMethod runs the retry state machine across the candidate
// chain and returns the final response status, the account used, the last
// error (if any) and any parsed token usage. The method is the client's
// (inference is POST; /v1/usage is GET; replays reuse the captured method).
func (s *Server) forwardWithRetryMethod(ctx context.Context, w http.ResponseWriter, f *forwardRequest) (int, string, error, store.Tokens) {
	body, path, method, model, home := f.body, f.path, f.method, f.model, f.home
	candidates := slices.Clone(f.candidates) // an idle account may move ahead
	var lastErr error
	// classFails counts 5xx / network failures per provider for this request.
	classFails := map[config.ProviderKind]int{}
	overBudget := func(p config.ProviderKind) bool { return classFails[p] > retryClassMax }
	var sent time.Time

	// successResult is the outcome of relaying a 2xx response. retry is true when
	// the reply failed before any of it reached the client (nothing was
	// written; reply holds it), so the failover chain can try the next account
	// silently.
	type successResult struct {
		status int
		acctID string
		err    error
		tokens store.Tokens
		retry  bool
		reply  *attemptWriter
	}
	// finishSuccess relays a successful upstream response to the client
	// (responses<->chat translation, passive rate-limit harvesting) and returns
	// the lifecycle result. Shared by the first attempt and the open-design
	// reasoning-effort repair retry below.
	finishSuccess := func(resp *http.Response, acctID string, acct *accounts.Account) successResult {
		f.sentAt = sent
		// Passive rate-limit harvesting: providers report remaining quota on
		// every response — when a counter is exhausted with a known reset,
		// cool the account down without waiting for the next poll or a 429
		// (zero extra requests).
		s.harvestRateLimits(acctID, resp.Header)
		aw := newAttemptWriter(ctx, w, f.meter)
		answered := time.Now()
		if resp.Body != nil {
			resp.Body = newStallReadCloser(resp.Body, func() time.Duration {
				if f.streaming && !aw.committed {
					return min(upstreamStreamStall, time.Until(answered.Add(upstreamFirstContent)))
				}
				return upstreamStreamStall
			})
		}
		tokens, copyErr := s.pipeReply(aw, resp, acct, f)
		err := aw.failure(copyErr)
		if err != nil && (ctx.Err() != nil || aw.writeErr != nil) {
			err = leftError(ctx)
		}
		res := successResult{status: resp.StatusCode, acctID: acctID, err: err, tokens: tokens}
		switch {
		case err == nil:
			aw.finish()
			s.modelServed(model)
			if acct.Invalid {
				s.opts.Accounts.ClearInvalid(acctID) // the key works after all
			}
		case leftStatus(err) != 0:
			res.status = leftStatus(err)
		case aw.committed:
			aw.abort(clientStreamProtocol(path), err)
		default:
			// The client has seen nothing: another account may answer.
			res.retry, res.reply = true, aw
		}
		return res
	}

	// sawLimit records that at least one candidate was skipped or benched for a
	// quota/rate limit: when the chain runs out, the client gets one clear
	// "all accounts exhausted" error instead of a raw upstream limit body.
	sawLimit := false
	// busy records that all Open-Design accounts stayed at their concurrency
	// cap; they are left alone for the rest of this pass.
	busy := false
	lastAcct := ""
	// An account already benched anywhere in the chain counts: the chain is
	// rotated so the router's pick leads, so a benched pinned account may
	// only come up after the fallback accounts have answered.
	for _, id := range candidates {
		if a, ok := s.opts.Accounts.Get(id); ok && a.Enabled && !a.Invalid && time.Now().Before(a.CooldownUntil) {
			sawLimit = true
			break
		}
	}
	// home is the provider the request is pinned to (/open-design/v1,
	// /opencode-go/v1, /commandcode/v1; "" for unpinned ids). It comes from
	// the route, never from the chain order: once the pinned account is
	// benched, the chain leads with a fallback-tier account. Accounts of other
	// providers form the fallback tier (router: crossProviderFailover).
	//
	// canServe filters what a provider cannot carry: the Command Code gateway
	// converter speaks OpenAI chat only, so an Anthropic /v1/messages request
	// never goes to it unless the client pinned Command Code itself.
	canServe := func(a accounts.Account) bool {
		if !backendFor(a.Provider).Accepts(path, home == a.Provider) {
			return false
		}
		// A provider whose catalog says the model is not served over this
		// endpoint at all (Unsupported) is skipped, never dispatched to.
		_, err := config.ProtocolFor(a.Provider, model, path)
		return !errors.Is(err, config.ErrUnsupportedProtocol)
	}
	// hasMore reports whether a later candidate can still be tried now. The
	// router snapshot may lag the registry by a moment, so eligibility is
	// re-checked against the live registry here.
	hasMore := func(i int) bool {
		for _, id := range candidates[i+1:] {
			if a, ok := s.opts.Accounts.Get(id); ok && eligibleForFailover(a, time.Now()) && canServe(a) && !overBudget(a.Provider) &&
				(!busy || a.Provider != config.ProviderOpenDesign) {
				return true
			}
		}
		return false
	}
	// hasMoreSameProvider reports whether a later eligible candidate of the
	// same provider can still be tried. A transient error retries the same
	// account first, before moving to another provider's accounts.
	hasMoreSameProvider := func(i int, provider config.ProviderKind) bool {
		for _, id := range candidates[i+1:] {
			if a, ok := s.opts.Accounts.Get(id); ok && eligibleForFailover(a, time.Now()) &&
				a.Provider == provider && canServe(a) && !overBudget(provider) {
				return true
			}
		}
		return false
	}

	// exhausted writes the one clear all-accounts-limited reply (never the
	// raw upstream body) and publishes the same all.limited event the router
	// path emits. Used when the chain runs out after a limit was seen, even
	// when the last candidate's own error is a non-limit one (e.g. 401).
	// When the caller waits for quota (quota_wait.go), nothing is written:
	// the caller holds the request and routes it again.
	// fallbackAfterLimit: the account that just failed is a fallback to
	// another provider, tried because the pinned provider's accounts hit
	// their limits. Its own error (say a 401) is then not the story: the
	// client gets the clear all-limited reply. Any other account's failure is
	// reported as itself; calling it "out of quota" hid real errors and, with a
	// far reset time, made clients stop retrying.
	fallbackAfterLimit := func(a accounts.Account) bool {
		return sawLimit && home != "" && a.Provider != home
	}

	// keep the last non-limit error of an account that was eligible and tried
	// (but not a fallback account after the pinned provider hit its limits):
	// if the rest of the chain ends limited, the client gets this real error
	// instead of a misleading "all accounts out of quota".
	var (
		keepStatus int
		keepAcct   string
		keepUerr   *upstream.Error
		keepBody   []byte
		keepHeader http.Header
		keepNetErr error
		haveKeep   bool
	)
	keepFailure := func(resp *http.Response, acctID string, uerr *upstream.Error, errBody []byte, acct accounts.Account) {
		if fallbackAfterLimit(acct) {
			return
		}
		status := resp.StatusCode
		if upstream.IsTransientUpstream(uerr) {
			status = http.StatusBadGateway
		}
		keepStatus, keepAcct, keepUerr = status, acctID, uerr
		keepBody = append([]byte(nil), errBody...)
		keepHeader = resp.Header.Clone()
		keepNetErr = nil
		haveKeep = true
	}
	keepNetFailure := func(acctID string, err error, acct accounts.Account) {
		if fallbackAfterLimit(acct) {
			return
		}
		keepAcct, keepNetErr, keepUerr = acctID, err, nil
		haveKeep = true
	}
	writeKept := func() (int, string, error, store.Tokens) {
		var provider config.ProviderKind
		if a, ok := s.opts.Accounts.Get(keepAcct); ok {
			provider = a.Provider
		}
		if keepNetErr != nil {
			return f.giveUp(provider, http.StatusBadGateway, keepAcct, keepNetErr, func() { writeBadGateway(w, keepNetErr) })
		}
		write := func() {
			writeUpstreamError(w, &http.Response{StatusCode: keepStatus, Header: keepHeader}, keepUerr, keepBody)
		}
		if isOutageStatus(keepStatus) && !upstream.IsTransientUpstream(keepUerr) {
			return f.giveUp(provider, keepStatus, keepAcct, keepUerr, write)
		}
		write()
		return keepStatus, keepAcct, keepUerr, store.Tokens{}
	}

	exhausted := func() (int, string, error, store.Tokens) {
		e := s.opts.Router.ExhaustedError(model, candidates)
		s.nameLimitCause(e, model, candidates, busy)
		if q := quotaWaitFrom(ctx); q.mayWait(e) {
			q.pending = e
			return e.StatusCode, lastAcct, errQuotaWait, store.Tokens{}
		}
		s.publishAllLimited(model, e)
		writeSynthesizedLimit(w, e)
		return e.StatusCode, lastAcct, e, store.Tokens{}
	}

	// free returns the concurrency slot of the account asked last.
	free := func() {}
	defer func() { free() }()
	for i := 0; i < len(candidates); i++ {
		acctID := candidates[i]
		free()
		// The client went away (cancel or disconnect): nothing left to
		// deliver, so no further account is tried and nothing is written.
		if ctx.Err() != nil {
			return clientLeft(ctx, acctID)
		}
		acct, ok := s.opts.Accounts.Get(acctID)
		if !ok {
			continue
		}
		// Never send to a disabled, invalid or benched account: a benched
		// one already said it is out of quota (or rate-limited) until its
		// reset, and asking again only wastes a round-trip.
		if !eligibleForFailover(acct, time.Now()) {
			if time.Now().Before(acct.CooldownUntil) {
				sawLimit = true
			}
			continue
		}
		if !canServe(acct) || overBudget(acct.Provider) || (busy && acct.Provider == config.ProviderOpenDesign) {
			continue
		}
		if acct.Provider == config.ProviderOpenDesign {
			// Any idle account of the provider will do: the first one that is
			// free moves to this place in the chain.
			var ids []string
			for _, id := range candidates[i:] {
				if a, ok := s.opts.Accounts.Get(id); ok && a.Provider == acct.Provider && eligibleForFailover(a, time.Now()) {
					ids = append(ids, id)
				}
			}
			id, release, err := s.odSlots.take(ctx, ids, openDesignQueueWait)
			if ctx.Err() != nil {
				if release != nil {
					release()
				}
				return clientLeft(ctx, acctID)
			}
			if err != nil {
				s.logf("%d Open-Design accounts stayed busy for %s", len(ids), openDesignQueueWait)
				busy, sawLimit = true, true
				continue
			}
			free = release
			if id != acctID {
				j := slices.Index(candidates, id)
				candidates = slices.Insert(slices.Delete(candidates, j, j+1), i, id)
				acctID = id
				acct, _ = s.opts.Accounts.Get(id)
			}
		}
		lastAcct = acctID
		useSuccess := func(resp *http.Response, acctID string, acct *accounts.Account) (int, string, error, store.Tokens, bool) {
			r := finishSuccess(resp, acctID, acct)
			if r.retry {
				last := &f.tries[len(f.tries)-1]
				last.Status = http.StatusBadGateway
				last.Error = "stream failed before content: " + clipLog(r.err.Error())
				s.logf("account %s: upstream stream failed before content: %s", acctID, clipLog(r.err.Error()))
				classFails[acct.Provider]++
				lastErr = r.err
				if hasMore(i) {
					keepNetFailure(acctID, r.err, *acct)
					return 0, acctID, r.err, store.Tokens{}, true
				}
				if r.reply.deliverOwnError() {
					return r.reply.status, acctID, r.err, r.tokens, false
				}
				status, aid, err, tok := f.giveUp(acct.Provider, http.StatusBadGateway, acctID, r.err, func() { writeBadGateway(w, r.err) })
				return status, aid, err, tok, false
			}
			return r.status, acctID, r.err, r.tokens, false
		}
		// Open-Design backends accept a narrower reasoning-effort vocabulary
		// than clients speak; apply the known per-model mappings before
		// forwarding (see open_design_reasoning.go).
		sendBody := body
		// OpenCode and Open-Design ids are bare ("deepseek-v4.1-flash"); a
		// vendor-prefixed Command Code slug ("deepseek/deepseek-v4.1-flash")
		// falling back to them is sent under its bare name. Command Code maps
		// bare ids to its slugs itself (mapModelToCommandSlug).
		sendBody = backendFor(acct.Provider).WireBody(sendBody)
		if nb, action := backendFor(acct.Provider).Normalize(model, sendBody); action != "" {
			s.logf("open-design reasoning effort for %s: %s", model, action)
			sendBody = nb
		}
		// OpenCode's Anthropic endpoint authenticates with x-api-key +
		// anthropic-version, whatever route the request came in on (an
		// /open-design/v1/messages request falling back to OpenCode arrives
		// with the Bearer style).
		acctStyle := backendFor(acct.Provider).StyleFor(path, f.style)
		send := func(b []byte) (*http.Response, error) {
			sent = time.Now()
			f.active.sending(acctID)
			resp, err := s.forwardWithTransportRetry(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
				WroteRequest: func(httptrace.WroteRequestInfo) { f.active.sent() },
			}), &acct, b, path, method, acctStyle)
			tr := store.RequestTry{AccountID: acctID, Provider: string(acct.Provider), DurationMS: time.Since(sent).Milliseconds()}
			if err != nil {
				tr.Error = clipLog(err.Error())
			} else {
				s.noteClock(resp.Header.Get("Date"), sent, time.Now())
				tr.Status = resp.StatusCode
				tr.RequestID = responseIDs(resp)
				if resp.StatusCode >= 400 {
					tr.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			}
			f.tries = append(f.tries, tr)
			return resp, err
		}
		resp, err := send(sendBody)
		if err != nil {
			// A canceled client is not an account failure: no failover, no
			// cooldown, no 502 written to a connection that is gone.
			if ctx.Err() != nil {
				return clientLeft(ctx, acctID)
			}
			// A malformed client body is not an upstream failure: it does not
			// depend on the account, so failover cannot help and a 502 would
			// blame the upstream for the client's bytes. Report it as the 400
			// it is, without retrying.
			if errors.Is(err, upstream.ErrMalformedBody) {
				writeMalformedBody(w, err)
				return http.StatusBadRequest, acctID, err, store.Tokens{}
			}
			// Tunnel down: fail closed on this account and move on. It is not
			// a transport retry, so the class-retry budget is untouched.
			if errors.Is(err, errEgressUnavailable) {
				lastErr = err
				if hasMore(i) {
					keepNetFailure(acctID, err, acct)
					continue
				}
				return f.giveUp(acct.Provider, http.StatusBadGateway, acctID, err, func() { writeBadGateway(w, err) })
			}
			// Network-level failure: treat like 5xx.
			s.logf("account %s request failed: %s", acctID, clipLog(err.Error()))
			lastErr = err
			classFails[acct.Provider]++
			if hasMore(i) {
				keepNetFailure(acctID, err, acct)
				continue
			}
			return f.giveUp(acct.Provider, http.StatusBadGateway, acctID, err, func() { writeBadGateway(w, err) })
		}

		// Success (or stream): pass through, no further retries.
		if resp.StatusCode < 400 {
			status, aid, err, tok, retry := useSuccess(resp, acctID, &acct)
			if retry {
				continue
			}
			return status, aid, err, tok
		}

		// Pre-stream error: parse and classify.
		errBody := readErrorBody(resp)
		// Open-Design rejects effort values its models do not know with a 400
		// enumerating the accepted set; rewrite the effort (alias xhigh→max
		// when possible, else drop it) and retry the SAME account once.
		// Bounded: at most one repair per candidate.
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
			if repaired, action, ok := backendFor(acct.Provider).Repair(sendBody, errBody); ok {
				s.logf("open-design reasoning effort repair for %s: %s (retrying once)", model, action)
				if resp2, err2 := send(repaired); err2 == nil {
					resp = resp2
					if resp.StatusCode < 400 {
						status, aid, err, tok, retry := useSuccess(resp, acctID, &acct)
						if retry {
							continue
						}
						return status, aid, err, tok
					}
					errBody = readErrorBody(resp)
				}
			}
		}
		v, uerr := classifyAttempt(acct.Provider, resp, errBody)
		// A temporary provider failure: try the same account once more before
		// trying another provider's accounts (same-provider accounts are still
		// tried first). When no later eligible same-provider account exists
		// this is the last account of its provider in play.
		if upstream.IsTransientUpstream(uerr) && !hasMoreSameProvider(i, acct.Provider) {
			s.logf("account %s: temporary provider error (HTTP %d) [%s; after %.1f s; %s], retrying once",
				acctID, resp.StatusCode, responseIDs(resp), time.Since(sent).Seconds(), requestShape(sendBody))
			resp2, err2 := send(sendBody)
			if err2 != nil && ctx.Err() != nil {
				return clientLeft(ctx, acctID)
			}
			if err2 == nil {
				if resp2.StatusCode < 400 {
					status, aid, err, tok, retry := useSuccess(resp2, acctID, &acct)
					if retry {
						continue
					}
					return status, aid, err, tok
				}
				errBody = readErrorBody(resp2)
				resp = resp2
				v, uerr = classifyAttempt(acct.Provider, resp, errBody)
			}
		}
		// A 403 with the plan-gate shape ("upgrade_required" / "Your Go
		// plan doesn't include API access") is the gateway's honest
		// entitlement answer: remember it so the UI surfaces the account
		// as "no API access" and later requests can short-circuit.
		if v.CommandPlanGated && s.opts.Command != nil && resp.StatusCode == http.StatusForbidden {
			s.opts.Command.RememberNotEntitled(acct.Key)
			s.opts.Accounts.MarkNoApiAccess(acctID)
		}
		lastErr = uerr

		// Open-Design plan gate (tier_request_kind_not_entitled): this account
		// may not serve THIS model. Move to the next account without a bench;
		// the account is not flagged — it keeps serving every other model.
		if v.PlanGatedOD {
			s.logf("account %s is not entitled to %s; trying the next account", acctID, model)
			if hasMore(i) {
				keepFailure(resp, acctID, uerr, errBody, acct)
				continue
			}
		}

		// Out of quota/balance or rate-limited: bench the account until its
		// reset and send the SAME request to the next candidate. The client
		// never sees the limit while another account can serve it.
		if kind := v.Limit; kind != upstream.LimitNone {
			until := benchUntil(uerr, acct, kind, time.Now())
			prevState := acct.State
			reason := "rate limited"
			var limitName quota.WindowName
			if kind == upstream.LimitQuota {
				reason = "quota exhausted"
				if name, named := limitWindowFor(uerr); named {
					limitName = name
				}
			} else if upstream.IsConcurrencyLimit(uerr) {
				reason = "concurrency limit"
			}
			s.opts.Accounts.MarkBenched(acctID, until, limitName, reason)
			s.logf("account %s %s (HTTP %d): benched until %s, failing over", acctID, reason, resp.StatusCode, until.UTC().Format(time.RFC3339))
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "rate-limited",
					PrevState: string(prevState), Until: until,
					Message: fmt.Sprintf("%s: benched until %s", reason, until.UTC().Format(time.RFC3339)),
				})
			}
			if s.opts.Poller != nil {
				s.opts.Poller.Trigger(acctID)
			}
			sawLimit = true
			continue
		}

		// A fallback provider that does not carry this model is skipped
		// without a bench: the account itself is fine. When it was the last
		// option after limits, the client gets the clear all-exhausted
		// message (the model does exist on the pinned provider).
		if acct.Provider != home && v.ModelNotFound && (hasMore(i) || sawLimit) {
			s.logf("account %s (%s) does not serve %s; trying the next provider", acctID, acct.Provider, model)
			continue
		}

		s.logf("account %s failed (HTTP %d): %s [%s; after %.1f s; %s]", acctID, resp.StatusCode, clipLog(uerr.Error()),
			responseIDs(resp), time.Since(sent).Seconds(), requestShape(sendBody))
		switch {
		case v.Auth:
			prevState := acct.State
			s.opts.Accounts.MarkInvalid(acctID, uerr.Message)
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "invalid",
					PrevState: string(prevState),
					Message:   "AuthError: account key rejected by upstream",
				})
			}
			if hasMore(i) {
				keepFailure(resp, acctID, uerr, errBody, acct)
				continue
			}
			if fallbackAfterLimit(acct) {
				return exhausted()
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		case v.CommandPlanGated:
			// The gateway says this account's plan has no API access: it can
			// never serve /alpha/generate, so fail over to the next candidate
			// (the entitlement was already remembered above). All candidates
			// plan-gated → pass the last 403 through.
			if hasMore(i) {
				keepFailure(resp, acctID, uerr, errBody, acct)
				continue
			}
			if fallbackAfterLimit(acct) {
				return exhausted()
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		default:
			// Generic 5xx: try the next account; a provider that keeps failing
			// is skipped (retryClassMax), the next provider is still tried.
			if v.ServerError {
				classFails[acct.Provider]++
				if hasMore(i) {
					keepFailure(resp, acctID, uerr, errBody, acct)
					continue
				}
			}
			if fallbackAfterLimit(acct) {
				return exhausted()
			}
			if f.holdTooLong && resp.StatusCode == http.StatusBadRequest && isContextLengthError(uerr) {
				f.writeTooLong = func() { writeUpstreamError(w, resp, uerr, errBody) }
				return resp.StatusCode, acctID, uerr, store.Tokens{}
			}
			// A temporary provider failure goes out as a 502: clients retry a
			// 5xx by themselves, while a 400 makes them stop.
			if upstream.IsTransientUpstream(uerr) {
				resp.StatusCode = http.StatusBadGateway
			} else if isOutageStatus(resp.StatusCode) {
				return f.giveUp(acct.Provider, resp.StatusCode, acctID, uerr, func() { writeUpstreamError(w, resp, uerr, errBody) })
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}
		}
	}

	// The chain ran out after quota/rate limits (or every remaining account
	// was already benched): one clear message naming when the first account
	// comes back — never the raw upstream limit body.
	if sawLimit {
		if haveKeep {
			return writeKept()
		}
		return exhausted()
	}
	if haveKeep {
		return writeKept()
	}

	// Unreachable when candidates is non-empty; defensive. Guard against a nil
	// lastErr (every candidate vanished via Accounts.Get between resolving the
	// chain and forwarding) so writeBadGateway never dereferences nil.
	if lastErr == nil {
		lastErr = fmt.Errorf("no eligible account candidates")
	}
	writeBadGateway(w, lastErr)
	return http.StatusBadGateway, "", lastErr, store.Tokens{}
}

// pipeReply writes a successful reply to aw in the format the client speaks.
func (s *Server) pipeReply(aw *attemptWriter, resp *http.Response, acct *accounts.Account, f *forwardRequest) (store.Tokens, error) {
	model, streaming := f.model, f.streaming
	gateway := backendFor(acct.Provider).GatewayReply()
	switch {
	// A responses→chat auto-translation must be undone downstream: the client
	// speaks responses and cannot parse a chat reply. Opencode accounts
	// convert directly; Command Code accounts go through the gateway first
	// and then back to responses (pipeCommandAsResponses).
	case f.translatedToChat && gateway:
		return s.pipeCommandAsResponses(aw, resp, streaming, model), nil
	case f.translatedToChat:
		return s.pipeChatAsResponses(aw, resp, streaming, model), nil
	// A chat→responses auto-translation (muse-spark) must be undone the same
	// way: the client speaks chat. Command Code replies come back in the
	// gateway shape, so they are rendered as responses first (buffered) and
	// then re-read as chat.
	case f.translatedToResponses && gateway:
		buf := &bufferedResponse{}
		s.pipeCommandAsResponses(buf, resp, streaming, model)
		status := buf.status
		if status == 0 {
			status = http.StatusOK
		}
		resp = &http.Response{
			StatusCode: status,
			Header:     buf.Header(),
			Body:       io.NopCloser(strings.NewReader(buf.body.String())),
		}
		return s.pipeResponsesAsChat(aw, resp, streaming, model), nil
	case f.translatedToResponses:
		return s.pipeResponsesAsChat(aw, resp, streaming, model), nil
	// A responses-protocol model served by the Command Code gateway: the
	// request was translated to the chat envelope per account, so the NDJSON
	// reply must come back in the responses shape.
	case f.path == "/v1/responses" && gateway:
		return s.pipeCommandAsResponses(aw, resp, streaming, model), nil
	}
	return s.pipeResponse(aw, resp, gateway, streaming, model)
}

// harvestRateLimits reads the upstream's rate-limit headers from a successful
// response and, when a quota counter is exhausted with a known reset time,
// places the account in cooldown until then. This reacts to an exhausted
// window faster than the interval poller and without spending an extra
// request. The window is attributed to the 5-hour rolling window (the
// shortest shared-plan window these headers describe); the next poll
// reconciles the exact per-window state.
func (s *Server) harvestRateLimits(acctID string, h http.Header) {
	if s.opts.Accounts == nil {
		return
	}
	info := upstream.ParseRateLimitHeaders(h)
	if !info.HasData || !info.Exhausted || info.Reset.IsZero() {
		return
	}
	if !info.Reset.After(time.Now()) {
		return
	}
	// Empty window name: a transient cooldown. A per-minute counter must not
	// mark the 5-hour window (or any window) exhausted; the poll decides that.
	prevState := quota.StateUnknown
	if a, ok := s.opts.Accounts.Get(acctID); ok {
		prevState = a.State
	}
	s.opts.Accounts.MarkCooldown(acctID, info.Reset, "")
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{
			Type: EventAccountState, AccountID: acctID, State: "rate-limited",
			PrevState: string(prevState), Until: info.Reset,
			Message: "rate-limit headers: cooldown until " + info.Reset.UTC().Format(time.RFC3339),
		})
	}
	if s.opts.Poller != nil {
		s.opts.Poller.Trigger(acctID)
	}
}

// isDialError reports whether err happened before a TCP connection to the
// upstream existed (refused, unreachable, dial timeout). Only these are safe
// to repeat against the same account; a reset or timeout after the request
// was written is not.
func isDialError(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// forwardWithTransportRetry issues the upstream request and retries the SAME
// account up to twice, with a short backoff (250 ms, then 750 ms), but only
// for dial-phase errors (isDialError): nothing was sent, so repeating is
// safe. Any other transport error (reset, header timeout, egress down, client
// cancel) returns at once so the failover chain decides: another account, or
// the same one again after a pause (outage_wait.go). Every error returned
// by doForwardMethod happens before any response bytes reach the client.
func (s *Server) forwardWithTransportRetry(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Response, error) {
	resp, err := s.doForwardMethod(ctx, acct, body, path, method, style)
	if err == nil || !isDialError(err) {
		return resp, err
	}
	for _, backoff := range []time.Duration{250 * time.Millisecond, 750 * time.Millisecond} {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		resp, err = s.doForwardMethod(ctx, acct, body, path, method, style)
		if err == nil || !isDialError(err) {
			return resp, err
		}
	}
	return resp, err
}

// doForwardMethod is doForward with an explicit method (replays reuse the
// captured method).
func (s *Server) doForwardMethod(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Response, error) {
	req, err := backendFor(acct.Provider).NewRequest(s, ctx, acct, body, path, method, style)
	if err != nil {
		return nil, err
	}
	return s.send(req, acct)
}

// limitWindowFor returns the quota window a usage-limit error is attributed
// to: the window it names, or the monthly default for an unnamed usage limit
// (the same attribution the failover loop applies when it marks the window).
func limitWindowFor(e *upstream.Error) (quota.WindowName, bool) {
	if e.LimitName != "" || e.IsUsageLimit() {
		return quotaWindowName(e.LimitName), true
	}
	return "", false
}

// quotaWindowName maps an upstream limitName to a quota.WindowName.
func quotaWindowName(name string) quota.WindowName {
	switch name {
	case "rolling":
		return quota.WindowRolling
	case "weekly":
		return quota.WindowWeekly
	default:
		return quota.WindowMonthly
	}
}

// eligibleForFailover reports whether acct may be sent a request right now: enabled,
// key not rejected, and not benched. It deliberately ignores the usage
// threshold — over-threshold accounts are the router's best-effort tier.
func eligibleForFailover(acct accounts.Account, now time.Time) bool {
	return acct.Enabled && !acct.KeyRefused(now) && !now.Before(acct.CooldownUntil)
}

// maxBench caps any bench: a stated reset months away is more likely bogus
// (or echoed text) than real, and an over-long bench is invisible downtime.
const maxBench = 35 * 24 * time.Hour

// benchUntil decides how long an account that answered with a quota or rate
// limit stays out of rotation. In order: the reset time the provider states
// in the error ("quota resets at <RFC3339>"), Retry-After, the account's own
// quota reset (authoritative providers only), else 1h for an exhausted quota
// and 60s for a rate limit.
func benchUntil(e *upstream.Error, acct accounts.Account, kind upstream.LimitKind, now time.Time) time.Time {
	until := benchUntilUncapped(e, acct, kind, now)
	if limit := now.Add(maxBench); until.After(limit) {
		return limit
	}
	return until
}

func benchUntilUncapped(e *upstream.Error, acct accounts.Account, kind upstream.LimitKind, now time.Time) time.Time {
	for _, src := range []string{e.Message, e.Raw} {
		if t, ok := upstream.ParseResetTime(src); ok && t.After(now) {
			return t
		}
	}
	if e.RetryAfterSecs > 0 {
		return now.Add(time.Duration(e.RetryAfterSecs) * time.Second)
	}
	// The account's own reading knows when its full windows reset (also an
	// Open-Design control-plane reading of the same plan).
	if kind == upstream.LimitQuota && acct.Quota.HardLimited() {
		if t := acct.Quota.BlockedUntil(); t.After(now) {
			return t
		}
	}
	if kind == upstream.LimitQuota && !acct.QuotaAdvisory && !acct.Quota.Advisory {
		// A usage-limit error names the window it hit: the bench follows that
		// window's reset, not the soonest reset of any window.
		if name, named := limitWindowFor(e); named {
			if t := acct.Quota.ResetFor(name); t.After(now) {
				return t
			}
		} else if t := acct.Quota.EarliestReset(); t.After(now) {
			return t
		}
	}
	if kind == upstream.LimitQuota {
		return now.Add(time.Hour)
	}
	return now.Add(60 * time.Second)
}

// clipLog keeps a logged upstream error short (it never carries a prompt; the
// cap keeps an unexpected body from filling the log).
func clipLog(s string) string {
	const max = 300
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
