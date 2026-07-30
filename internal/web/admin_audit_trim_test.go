package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// trimEnv is a test env whose backup dir points at a fresh temp dir.
func trimEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	dir := t.TempDir()
	e := newTestEnvWith(t, func(c *config.Config) { c.Backup.Dir = dir })
	return e, dir
}

func seedAudit(t *testing.T, e *testEnv, ageDays int64, action string) {
	t.Helper()
	ctx := context.Background()
	entry := model.AuditEntry{ActorUserID: "seed", ActorEmail: "seed@x", Action: action,
		Target: "t", Detail: "d", IP: "9.9.9.9",
		CreatedTime: time.Now().UnixMilli() - ageDays*86_400_000}
	if err := e.st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, &entry) }); err != nil {
		t.Fatal(err)
	}
}

func auditLogFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, en := range ents {
		if strings.HasSuffix(en.Name(), ".auditlog") {
			out = append(out, en.Name())
		}
	}
	return out
}

func TestAuditTrimArchivesAndDeletes(t *testing.T) {
	e, dir := trimEnv(t)
	seedAudit(t, e, 100, "login.success")
	seedAudit(t, e, 40, "login.failure")
	seedAudit(t, e, 1, "login.success")
	e.login(adminEmail, adminPass)

	resp := e.postForm("/admin/audit/trim", url.Values{"csrf": {e.csrf()}, "days": {"30"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("trim status %d", resp.StatusCode)
	}

	files := auditLogFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("archive files = %v, want exactly 1", files)
	}
	fi, err := os.Stat(filepath.Join(dir, files[0]))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("archive mode %v, want 0600", fi.Mode().Perm())
	}

	// Archive holds exactly the two old rows as parseable JSONL.
	f, err := os.Open(filepath.Join(dir, files[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var archived []model.AuditEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var en model.AuditEntry
		if err := json.Unmarshal(sc.Bytes(), &en); err != nil {
			t.Fatalf("bad JSONL: %v", err)
		}
		archived = append(archived, en)
	}
	if len(archived) != 2 || archived[0].Action != "login.success" || archived[1].Action != "login.failure" {
		t.Fatalf("archived = %+v", archived)
	}
	if archived[0].IP != "9.9.9.9" || archived[0].ActorEmail != "seed@x" {
		t.Fatalf("archive lost fields: %+v", archived[0])
	}

	// DB keeps the young row, the login entries from this test's session, and
	// gained an audit.trim entry naming the archive file.
	ctx := context.Background()
	rows, err := e.st.Read().AuditPage(ctx, store.AuditFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var trimEntries, oldSeeds int
	for _, en := range rows {
		if en.Action == audit.AuditTrim {
			trimEntries++
			if en.Target != files[0] || !strings.Contains(en.Detail, "count=2") {
				t.Errorf("trim audit entry = %+v", en)
			}
		}
		if en.ActorUserID == "seed" && en.CreatedTime < time.Now().UnixMilli()-30*86_400_000 {
			oldSeeds++
		}
	}
	if trimEntries != 1 || oldSeeds != 0 {
		t.Fatalf("trimEntries=%d oldSeeds=%d rows=%d", trimEntries, oldSeeds, len(rows))
	}
}

func TestAuditTrimRejectsBadInput(t *testing.T) {
	e, dir := trimEnv(t)
	seedAudit(t, e, 100, "login.success")
	e.login(adminEmail, adminPass)
	csrf := e.csrf()

	for _, days := range []string{"6", "0", "-5", "abc", "", "1e3", "36501"} {
		resp := e.postForm("/admin/audit/trim", url.Values{"csrf": {csrf}, "days": {days}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("days=%q status %d", days, resp.StatusCode)
		}
	}
	if files := auditLogFiles(t, dir); len(files) != 0 {
		t.Fatalf("rejected input still created archives: %v", files)
	}
	rows, _ := e.st.Read().AuditPage(context.Background(), store.AuditFilter{Actor: "seed", Limit: 10})
	if len(rows) != 1 {
		t.Fatalf("rejected input deleted rows: %d left", len(rows))
	}
}

func TestAuditTrimNothingToTrim(t *testing.T) {
	e, dir := trimEnv(t)
	e.login(adminEmail, adminPass)
	resp := e.postForm("/admin/audit/trim", url.Values{"csrf": {e.csrf()}, "days": {"30"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if files := auditLogFiles(t, dir); len(files) != 0 {
		t.Fatalf("empty trim left files behind: %v", files)
	}
}

func TestAuditTrimAuthz(t *testing.T) {
	e, dir := trimEnv(t)
	seedAudit(t, e, 100, "login.success")

	// Non-admin: forbidden.
	e.login(userEmail, userPass)
	resp := e.postForm("/admin/audit/trim", url.Values{"csrf": {e.csrf()}, "days": {"30"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin trim status %d, want 403", resp.StatusCode)
	}

	// Admin without a CSRF token: forbidden.
	e.login(adminEmail, adminPass)
	resp = e.postForm("/admin/audit/trim", url.Values{"days": {"30"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-csrf trim status %d, want 403", resp.StatusCode)
	}

	// Anonymous: bounced to login.
	anon := e.freshClient()
	resp = e.postFormAs(anon, "/admin/audit/trim", url.Values{"days": {"30"}})
	if resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous trim status %d", resp.StatusCode)
	}

	if files := auditLogFiles(t, dir); len(files) != 0 {
		t.Fatalf("unauthorized requests created archives: %v", files)
	}
	rows, _ := e.st.Read().AuditPage(context.Background(), store.AuditFilter{Actor: "seed", Limit: 10})
	if len(rows) != 1 {
		t.Fatalf("unauthorized requests deleted rows")
	}
}
