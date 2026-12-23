package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/goproxy/goproxy-core/internal/store"
)

// A request can end before its answer in three ways, which all cancel its
// context: the client goes away, somebody presses Cancel in GoProxy (Now
// panel, phone app), or GoProxy has to stop. In the last two the client is
// still there and gets an error: one it does not repeat by itself after a
// Cancel, one it does repeat after a restart.
var (
	errClientLeft         = errors.New("the client closed the connection before the answer ended")
	errCancelledInGoProxy = errors.New("cancelled in GoProxy")
	errRestarting         = errors.New("shutdown: request interrupted; retry")
)

// leftError says who ended the request whose context is done.
func leftError(ctx context.Context) error {
	for _, err := range []error{errCancelledInGoProxy, errRestarting} {
		if errors.Is(context.Cause(ctx), err) {
			return err
		}
	}
	return errClientLeft
}

// leftStatus is the recorded status for a leftError, 0 for any other error.
func leftStatus(err error) int {
	switch {
	case errors.Is(err, errClientLeft), errors.Is(err, errCancelledInGoProxy):
		return store.StatusClientLeft
	case errors.Is(err, errRestarting):
		return http.StatusServiceUnavailable
	}
	return 0
}

// clientLeft is the forwarding result of a request that ended before its
// answer. No account is blamed for it.
func clientLeft(ctx context.Context, acctID string) (int, string, error, store.Tokens) {
	err := leftError(ctx)
	return leftStatus(err), acctID, err, store.Tokens{}
}

// endLeft records a request that ended while it waited, and answers the client
// if it is still there.
func endLeft(ctx context.Context, hw *holdableWriter, rec *store.RequestRecord) {
	err := leftError(ctx)
	rec.Status, rec.Error = leftStatus(err), err.Error()
	answerLeft(hw, err)
}

// answerLeft tells a client that is still there why its request ended.
func answerLeft(hw *holdableWriter, err error) {
	switch {
	case errors.Is(err, errCancelledInGoProxy):
		writeCancelled(hw)
	case errors.Is(err, errRestarting) && !hw.started():
		writeShutdownRetry(hw)
	case errors.Is(err, errRestarting) && hw.streams():
		_, _ = hw.ResponseWriter.Write([]byte("\n")) // ends an event cut in the middle
		writeShutdownStreamError(hw.ResponseWriter, hw.protocol)
	}
}

// started reports whether the client has the headers.
func (h *holdableWriter) started() bool {
	h.quiet() // it may be sending them right now
	return h.held || h.sent
}

// streams reports whether the started reply is an event stream. In any other
// one there is no place for an error: half a JSON body is refused as it is.
func (h *holdableWriter) streams() bool {
	return strings.HasPrefix(h.Header().Get("Content-Type"), "text/event-stream")
}

// writeCancelled tells the client that its request was cancelled in GoProxy,
// with an error that opencode, Claude Code and Codex all show and do not
// repeat.
func writeCancelled(hw *holdableWriter) {
	const typ, code, msg = "invalid_request_error", "cancelled", "This request was cancelled in GoProxy."
	if !hw.started() {
		h := hw.Header()
		h.Set("Content-Type", "application/json")
		hw.WriteHeader(store.StatusClientLeft)
		_ = json.NewEncoder(hw).Encode(map[string]any{
			"type": "error", "error": map[string]any{"type": typ, "code": code, "message": msg}})
		return
	}
	if !hw.streams() {
		return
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
