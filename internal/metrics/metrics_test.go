package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, h http.Handler, auth string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestMetricsExposed(t *testing.T) {
	m := New(func() float64 { return 3 })
	m.ObserveHTTP("api", "items", "GET", 200, 5*time.Millisecond)
	m.SyncUpload()
	m.SetDBUp("sqlite", true)

	res, body := scrape(t, m.Handler(""), "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	for _, want := range []string{
		"noplin_http_requests_total",
		"noplin_sync_item_uploads_total",
		"noplin_active_sessions",
		"noplin_db_up",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scrape missing %q", want)
		}
	}
}

func TestBearerGuard(t *testing.T) {
	m := New(nil)
	h := m.Handler("s3cr3t")

	if res, _ := scrape(t, h, ""); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token should be 401, got %d", res.StatusCode)
	}
	if res, _ := scrape(t, h, "Bearer wrong"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token should be 401, got %d", res.StatusCode)
	}
	if res, _ := scrape(t, h, "Bearer s3cr3t"); res.StatusCode != http.StatusOK {
		t.Fatalf("correct token should be 200, got %d", res.StatusCode)
	}
}
