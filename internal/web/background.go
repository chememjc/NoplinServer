package web

import (
	"context"
	"net/http"
	"time"
)

// maxBackgroundJobs bounds concurrent detached work (currently SMTP sends).
// Each job holds a socket and a goroutine for as long as the remote server
// takes to answer, so an unbounded `go doSomething()` per request turns a slow
// or hostile mail server into a resource leak.
const maxBackgroundJobs = 8

// background runs fn detached from the request.
//
// It exists for work that must not influence the response — chiefly sending
// mail. Doing that inline makes response latency depend on the SMTP
// conversation, which turns "did this address exist?" into a timing oracle on
// /forgot no matter how carefully the rendered body is kept identical.
//
// The context carries the request's values but not its cancellation, since the
// request is finished by the time fn runs. When the worker pool is saturated
// the job is dropped rather than queued: mail is best-effort, and the caller
// has already told the user "if that address exists, a link is on its way".
func (h *Handler) background(r *http.Request, name string, fn func(ctx context.Context) error) {
	h.backgroundFrom(r.Context(), name, fn)
}

// backgroundFrom is background for callers that have no request — e.g. the
// share-invite notifier, which the service layer fires after its transaction
// commits. Only the context's values survive into the job; cancellation and
// deadline are dropped either way.
func (h *Handler) backgroundFrom(ctx context.Context, name string, fn func(ctx context.Context) error) {
	// WithoutCancel keeps the caller's values but drops its deadline along
	// with its cancellation, which would leave an SMTP conversation with a
	// hostile or hung server running forever and holding a pool slot. Give the
	// detached work its own bound.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backgroundJobTimeout)
	select {
	case h.bgSem <- struct{}{}:
	default:
		cancel()
		h.log.Warn("web: background job dropped, worker pool saturated", "job", name)
		return
	}
	h.bgWG.Add(1)
	go func() {
		defer cancel()
		defer h.bgWG.Done()
		defer func() { <-h.bgSem }()
		if err := fn(ctx); err != nil {
			h.log.Error("web: background job failed", "job", name, "err", err)
		}
	}()
}

// waitBackground blocks until all in-flight background jobs finish. Tests use
// it to observe the effects of detached work (e.g. that a reset mail was
// sent) without sleeping.
func (h *Handler) waitBackground() { h.bgWG.Wait() }

// maxConcurrentImports caps simultaneous JEX imports across all users. Peak
// temp-disk use is roughly two archives per in-flight import (the upload spool
// plus the per-resource blob spool), so this is what keeps a handful of
// concurrent 100 MiB uploads from exhausting a small /tmp.
const maxConcurrentImports = 2

// backgroundJobTimeout bounds one detached job. Sized for a slow SMTP
// handshake, not for anything interactive.
const backgroundJobTimeout = 60 * time.Second
