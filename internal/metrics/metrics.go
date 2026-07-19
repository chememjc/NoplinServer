// Package metrics exposes Prometheus instrumentation for Noplin Server. The
// registry is served on a dedicated listener (see cmd/noplin/serve.go), never
// on the public app port, and can be bearer-token guarded.
//
// Labels are deliberately low-cardinality: HTTP metrics are keyed by a coarse
// route class (e.g. "items", "sessions") rather than the raw path, and never by
// user, so a busy server can't blow up the time-series count.
package metrics

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the registered collectors.
type Metrics struct {
	reg *prometheus.Registry

	httpRequests *prometheus.CounterVec   // handler, route_class, method, status
	httpLatency  *prometheus.HistogramVec // handler, route_class

	syncUploads   prometheus.Counter
	syncDownloads prometheus.Counter

	reconcilerPasses   prometheus.Counter
	reconcilerDuration prometheus.Histogram

	backupLastRun    prometheus.Gauge // unix seconds of last backup
	backupLastStatus prometheus.Gauge // 1 success, 0 failure

	dbUp *prometheus.GaugeVec // driver
}

// New builds and registers the collectors. sessionCount, if non-nil, backs the
// noplin_active_sessions gauge (evaluated at scrape time).
func New(sessionCount func() float64) *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		reg: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "noplin_http_requests_total",
			Help: "HTTP requests by handler, route class, method and status.",
		}, []string{"handler", "route_class", "method", "status"}),
		httpLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "noplin_http_request_duration_seconds",
			Help:    "HTTP request latency by handler and route class.",
			Buckets: prometheus.DefBuckets,
		}, []string{"handler", "route_class"}),
		syncUploads: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "noplin_sync_item_uploads_total",
			Help: "Sync item uploads (PUT /api/items).",
		}),
		syncDownloads: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "noplin_sync_item_downloads_total",
			Help: "Sync item downloads (GET /api/items).",
		}),
		reconcilerPasses: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "noplin_reconciler_passes_total",
			Help: "Share reconciler passes completed.",
		}),
		reconcilerDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "noplin_reconciler_pass_duration_seconds",
			Help:    "Share reconciler pass duration.",
			Buckets: prometheus.DefBuckets,
		}),
		backupLastRun: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "noplin_backup_last_run_timestamp_seconds",
			Help: "Unix time of the last backup attempt.",
		}),
		backupLastStatus: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "noplin_backup_last_status",
			Help: "Result of the last backup (1 = success, 0 = failure).",
		}),
		dbUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "noplin_db_up",
			Help: "Database reachability (1 = up, 0 = down), by driver.",
		}, []string{"driver"}),
	}
	reg.MustRegister(
		m.httpRequests, m.httpLatency, m.syncUploads, m.syncDownloads,
		m.reconcilerPasses, m.reconcilerDuration, m.backupLastRun, m.backupLastStatus, m.dbUp,
	)
	if sessionCount != nil {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "noplin_active_sessions",
			Help: "Active (unexpired) sessions.",
		}, sessionCount))
	}
	return m
}

// ObserveHTTP records one served HTTP request.
func (m *Metrics) ObserveHTTP(handler, routeClass, method string, status int, dur time.Duration) {
	if m == nil {
		return
	}
	m.httpRequests.WithLabelValues(handler, routeClass, method, strconv.Itoa(status)).Inc()
	m.httpLatency.WithLabelValues(handler, routeClass).Observe(dur.Seconds())
}

// SyncUpload / SyncDownload count sync item transfers.
func (m *Metrics) SyncUpload() {
	if m != nil {
		m.syncUploads.Inc()
	}
}

func (m *Metrics) SyncDownload() {
	if m != nil {
		m.syncDownloads.Inc()
	}
}

// ReconcilerPass records a completed reconciler pass and its duration.
func (m *Metrics) ReconcilerPass(dur time.Duration) {
	if m == nil {
		return
	}
	m.reconcilerPasses.Inc()
	m.reconcilerDuration.Observe(dur.Seconds())
}

// BackupResult records the outcome of a backup attempt.
func (m *Metrics) BackupResult(at time.Time, ok bool) {
	if m == nil {
		return
	}
	m.backupLastRun.Set(float64(at.Unix()))
	if ok {
		m.backupLastStatus.Set(1)
	} else {
		m.backupLastStatus.Set(0)
	}
}

// SetDBUp records database reachability for a driver.
func (m *Metrics) SetDBUp(driver string, up bool) {
	if m == nil {
		return
	}
	v := 0.0
	if up {
		v = 1
	}
	m.dbUp.WithLabelValues(driver).Set(v)
}

// Handler returns the /metrics HTTP handler. When token is non-empty, requests
// must present "Authorization: Bearer <token>".
func (m *Metrics) Handler(token string) http.Handler {
	h := promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
	if token == "" {
		return h
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
