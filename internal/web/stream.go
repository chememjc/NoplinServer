package web

import (
	"io"
	"net/http"
	"time"
)

// streamWriter wraps w so a long response keeps making progress under the
// server-wide security.write_timeout.
//
// A global WriteTimeout is what stops a slow-reading client from pinning a
// connection forever, but applied naively it also truncates legitimate long
// transfers: a multi-gigabyte JEX export can easily outlast any fixed
// deadline. Pushing the deadline forward on each chunk keeps the timeout
// meaningful — it now bounds the gap between writes rather than the total
// duration — so a stalled peer is still cut off while a slow but advancing
// download runs to completion.
//
// When no write timeout is configured the ResponseWriter is returned as-is.
func (h *Handler) streamWriter(w http.ResponseWriter) io.Writer {
	if h.writeTimeout <= 0 {
		return w
	}
	return &deadlineWriter{w: w, rc: http.NewResponseController(w), d: h.writeTimeout}
}

type deadlineWriter struct {
	w  io.Writer
	rc *http.ResponseController
	d  time.Duration
}

func (dw *deadlineWriter) Write(p []byte) (int, error) {
	// SetWriteDeadline reports ErrNotSupported for ResponseWriters that do not
	// expose the underlying conn (httptest's recorder, some middleware
	// wrappers). There is no deadline to extend in that case, so the error is
	// not actionable and the write proceeds either way.
	_ = dw.rc.SetWriteDeadline(time.Now().Add(dw.d))
	return dw.w.Write(p)
}
