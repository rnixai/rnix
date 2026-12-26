package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// IdleTimer wraps a context with an idle deadline semantics:
// the context is cancelled when no activity (Reset) is observed for
// the configured duration.
//
// This is used by streaming LLM drivers (subprocess CLI and SSE HTTP)
// where the Call() lifetime may legitimately span many minutes while
// events stream in. A wall-clock timeout would incorrectly kill a
// healthy process that is steadily emitting events. An idle timeout
// only fires when the stream truly stalls.
//
// Lifecycle:
//
//	ctx, idle, cancel := NewIdleTimer(parentCtx, 3*time.Minute)
//	defer cancel()
//	for scanner.Scan() {
//	    idle.Reset()
//	    ... process event ...
//	}
//
// If idleAfter <= 0, the timer is a no-op (ctx is returned unchanged
// aside from a nop cancel); callers retain the parent deadline only.
type IdleTimer struct {
	idleAfter time.Duration
	timer     *time.Timer
	cancel    context.CancelCauseFunc

	mu     sync.Mutex
	closed bool
}

// ErrIdleTimeout is attached as the cancellation cause when the idle
// deadline elapses without a Reset call. Callers inspecting the
// context error can use errors.Is(context.Cause(ctx), ErrIdleTimeout)
// to distinguish idle timeout from parent cancellation.
var ErrIdleTimeout = errIdleTimeout{}

type errIdleTimeout struct{}

func (errIdleTimeout) Error() string { return "idle timeout: no stream activity" }

// NewIdleTimer returns a derived context that is cancelled when Reset
// has not been called for idleAfter. The returned cancel function must
// be called to release resources; calling it also stops the timer.
//
// Reset() should be called once for every meaningful activity event
// (stdout line, SSE event, partial response chunk) from the upstream
// stream. It is safe to call Reset() concurrently and after cancel().
func NewIdleTimer(parent context.Context, idleAfter time.Duration) (context.Context, *IdleTimer, context.CancelFunc) {
	ctx, cancelCause := context.WithCancelCause(parent)
	t := &IdleTimer{
		idleAfter: idleAfter,
		cancel:    cancelCause,
	}
	ctx = context.WithValue(ctx, idleTimerCtxKey{}, t)
	if idleAfter > 0 {
		t.timer = time.AfterFunc(idleAfter, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.closed {
				return
			}
			cancelCause(ErrIdleTimeout)
		})
	}
	cancel := func() {
		t.mu.Lock()
		t.closed = true
		if t.timer != nil {
			t.timer.Stop()
		}
		t.mu.Unlock()
		cancelCause(context.Canceled)
	}
	return ctx, t, cancel
}

// idleTimerCtxKey carries the IdleTimer to the HTTP layer.
type idleTimerCtxKey struct{}

// idleActivityMiddleware makes every byte of a response body postpone the idle
// deadline. The SDKs swallow keep-alives ("ping" events, ": keep-alive"
// comments), so counting only their events would cancel a request that the
// server is still queueing or thinking about.
func idleActivityMiddleware(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	resp, err := next(req)
	if t, ok := req.Context().Value(idleTimerCtxKey{}).(*IdleTimer); ok && resp != nil && resp.Body != nil {
		t.Reset()
		resp.Body = &idleActivityBody{ReadCloser: resp.Body, idle: t}
	}
	return resp, err
}

type idleActivityBody struct {
	io.ReadCloser
	idle *IdleTimer
}

func (b *idleActivityBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.idle.Reset()
	}
	return n, err
}

// Reset postpones the idle deadline by idleAfter. Safe for concurrent
// use. A no-op if the timer has been cancelled or idleAfter <= 0.
func (t *IdleTimer) Reset() {
	if t == nil || t.timer == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.timer.Reset(t.idleAfter)
}

// sendFinal delivers a stream's last event ("done" or "error"). parent must be
// the caller's context, NOT the idle-timer context: after an idle timeout the
// latter is already cancelled, and selecting on it drops the error about half
// the time — the consumer then sees partial text with no failure attached.
func sendFinal(parent context.Context, ch chan<- StreamEvent, ev StreamEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case ch <- ev:
	case <-parent.Done():
	}
}

// streamEndError maps the error that ended a stream: an idle timeout surfaces
// as ErrTimeout (the SDKs report it as a bare "context canceled"), anything
// else goes through the driver's own classification.
func streamEndError(ctx context.Context, provider string, err error, classify func(error) error) error {
	if IsStreamTimeout(ctx) {
		return NewLLMError(provider, 0, ErrTimeout)
	}
	return classify(err)
}

// errNoStopReason is the failure for a stream that closed cleanly without the
// provider's stop/finish reason: the text received so far is only a prefix of
// the answer. The check deliberately ignores OpenAI's trailing [DONE] marker,
// which some compatible endpoints omit.
func errNoStopReason(provider string) error {
	return NewLLMError(provider, 0, fmt.Errorf("stream ended without a stop reason: %w", ErrStreamIncomplete))
}

// IsStreamTimeout reports whether ctx.Err() reflects either a wall-clock
// deadline exceeded (context.WithTimeout) or an idle timeout from
// IdleTimer. Drivers use this to map ctx cancellation to ErrTimeout
// uniformly regardless of which timeout model is in play.
func IsStreamTimeout(ctx context.Context) bool {
	if ctx == nil || ctx.Err() == nil {
		return false
	}
	if ctx.Err() == context.DeadlineExceeded {
		return true
	}
	cause := context.Cause(ctx)
	_, ok := cause.(errIdleTimeout)
	return ok
}
