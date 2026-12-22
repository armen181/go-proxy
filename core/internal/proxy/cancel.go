package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/goproxy/goproxy-core/internal/store"
)

// A request can end before its answer in two ways: the client goes away, or
// somebody presses Cancel in GoProxy (Now panel, phone app). Both cancel the
// request's context and are recorded with store.StatusClientLeft. After a
// Cancel the client is still there, so it gets an error that it does not
// repeat by itself.

// errClientLeft is recorded when the client closed the connection before the
// answer ended: stopped by the user, or the client itself went away.
var errClientLeft = errors.New("the client closed the connection before the answer ended")

// errCancelledInGoProxy is the cancel cause of the Cancel action.
var errCancelledInGoProxy = errors.New("cancelled in GoProxy")

// leftError says who ended the request whose context is done.
func leftError(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), errCancelledInGoProxy) {
		return errCancelledInGoProxy
	}
	return errClientLeft
}

// clientLeft is the forwarding result of a request that ended before its
// answer. No account is blamed for it.
func clientLeft(ctx context.Context, acctID string) (int, string, error, store.Tokens) {
	return store.StatusClientLeft, acctID, leftError(ctx), store.Tokens{}
}

// endLeft records a request that ended while it waited, and answers the client
// if it is still there.
func endLeft(ctx context.Context, hw *holdableWriter, rec *store.RequestRecord) {
	err := leftError(ctx)
	rec.Status, rec.Error = store.StatusClientLeft, err.Error()
	if errors.Is(err, errCancelledInGoProxy) {
		writeCancelled(hw)
	}
}

// writeCancelled tells the client that its request was cancelled in GoProxy,
// with an error that opencode, Claude Code and Codex all show and do not
// repeat.
func writeCancelled(hw *holdableWriter) {
	const typ, code, msg = "invalid_request_error", "cancelled", "This request was cancelled in GoProxy."
	if !hw.held && !hw.sent {
		h := hw.Header()
		h.Set("Content-Type", "application/json")
		hw.WriteHeader(store.StatusClientLeft)
		_ = json.NewEncoder(hw).Encode(map[string]any{
			"type": "error", "error": map[string]any{"type": typ, "code": code, "message": msg}})
		return
	}
	if !strings.HasPrefix(hw.Header().Get("Content-Type"), "text/event-stream") {
		return // half a JSON body: clients refuse it
	}
	frame := streamErrorFrame(hw.protocol, typ, code, msg)
	if hw.protocol == "responses" {
		// Codex repeats a failed response unless the code is this one.
		b, _ := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
			"id": "resp_goproxy_cancelled", "object": "response", "status": "failed", "output": []any{},
			"error": map[string]any{"code": "invalid_prompt", "message": msg}}})
		frame = append(append([]byte("event: response.failed\ndata: "), b...), "\n\n"...)
	}
	// The blank line ends an event that Cancel cut in the middle.
	_, _ = hw.ResponseWriter.Write(append([]byte("\n"), frame...))
	hw.Flush()
}
