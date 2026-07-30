package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

func settingValue(t *testing.T, e *testEnv, key string) (string, bool) {
	t.Helper()
	v, ok, err := e.st.Read().SettingGet(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return v, ok
}

func TestBackupSchedulePersistsAndAudits(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)

	form := url.Values{"csrf": {e.csrf()}, "enabled": {"1"},
		"interval_value": {"6"}, "interval_unit": {"hours"}, "anchor_time": {"03:30"}}
	resp := e.postForm("/admin/backup/schedule", form)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("schedule status %d", resp.StatusCode)
	}

	for key, want := range map[string]string{
		settings.BackupEnabled:       "true",
		settings.BackupIntervalValue: "6",
		settings.BackupIntervalUnit:  "hours",
		settings.BackupAnchorTime:    "03:30",
	} {
		if v, ok := settingValue(t, e, key); !ok || v != want {
			t.Errorf("%s = %q (present=%t), want %q", key, v, ok, want)
		}
	}

	rows, _ := e.st.Read().AuditPage(context.Background(), store.AuditFilter{Action: audit.BackupScheduleChange, Limit: 5})
	if len(rows) != 1 || !strings.Contains(rows[0].Detail, "interval=6 hours") {
		t.Fatalf("schedule-change audit rows = %+v", rows)
	}

	// The page reflects the stored schedule and computes a next run.
	_, body := e.get("/admin/backup")
	for _, want := range []string{`value="6"`, `value="03:30"`, "Next scheduled backup:"} {
		if !strings.Contains(body, want) {
			t.Errorf("backup page missing %q", want)
		}
	}
	if !strings.Contains(body, "UTC") {
		t.Errorf("backup page shows no computed next-run time")
	}
}

func TestBackupScheduleRejectsInvalid(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	csrf := e.csrf()

	cases := []url.Values{
		{"interval_value": {"0"}, "interval_unit": {"hours"}, "anchor_time": {"03:00"}},
		{"interval_value": {"745"}, "interval_unit": {"hours"}, "anchor_time": {"03:00"}},
		{"interval_value": {"32"}, "interval_unit": {"days"}, "anchor_time": {"03:00"}},
		{"interval_value": {"-1"}, "interval_unit": {"days"}, "anchor_time": {"03:00"}},
		{"interval_value": {"6"}, "interval_unit": {"weeks"}, "anchor_time": {"03:00"}},
		{"interval_value": {"6"}, "interval_unit": {"hours"}, "anchor_time": {"25:00"}},
		{"interval_value": {"6"}, "interval_unit": {"hours"}, "anchor_time": {"3pm"}},
		{"interval_value": {"abc"}, "interval_unit": {"hours"}, "anchor_time": {"03:00"}},
		{"interval_value": {""}, "interval_unit": {"hours"}, "anchor_time": {"03:00"}},
	}
	for _, form := range cases {
		form.Set("csrf", csrf)
		form.Set("enabled", "1")
		resp := e.postForm("/admin/backup/schedule", form)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("%v: status %d", form, resp.StatusCode)
		}
	}
	// Nothing persisted: every key still absent.
	for _, key := range []string{settings.BackupEnabled, settings.BackupIntervalValue,
		settings.BackupIntervalUnit, settings.BackupAnchorTime} {
		if v, ok := settingValue(t, e, key); ok {
			t.Errorf("invalid input persisted %s=%q", key, v)
		}
	}
}

func TestBackupScheduleAuthz(t *testing.T) {
	e := newTestEnv(t)
	valid := url.Values{"enabled": {"1"}, "interval_value": {"6"},
		"interval_unit": {"hours"}, "anchor_time": {"03:00"}}

	e.login(userEmail, userPass)
	form := url.Values{}
	for k, v := range valid {
		form[k] = v
	}
	form.Set("csrf", e.csrf())
	if resp := e.postForm("/admin/backup/schedule", form); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin schedule status %d, want 403", resp.StatusCode)
	}
	// Non-admin cannot even view the page.
	if resp, _ := e.get("/admin/backup"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin backup page status %d, want 403", resp.StatusCode)
	}

	e.login(adminEmail, adminPass)
	if resp := e.postForm("/admin/backup/schedule", valid); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-csrf schedule status %d, want 403", resp.StatusCode)
	}
	for _, key := range []string{settings.BackupEnabled, settings.BackupIntervalValue} {
		if _, ok := settingValue(t, e, key); ok {
			t.Errorf("unauthorized request persisted %s", key)
		}
	}
}

// The schedule keys must stay out of the generic settings handler: only the
// dedicated validated route may write them, and the runner-status keys must
// not be writable over HTTP at all.
func TestBackupKeysRejectedByGenericSettingsHandler(t *testing.T) {
	e := newTestEnv(t)
	e.login(adminEmail, adminPass)
	csrf := e.csrf()
	for _, key := range []string{settings.BackupEnabled, settings.BackupIntervalValue,
		settings.BackupIntervalUnit, settings.BackupAnchorTime,
		settings.BackupLastRunMS, settings.BackupLastStatus} {
		resp := e.postForm("/admin/settings/"+key, url.Values{"csrf": {csrf}, "value": {"true"}})
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("generic handler accepted %s: status %d, want 404", key, resp.StatusCode)
		}
		if _, ok := settingValue(t, e, key); ok {
			t.Errorf("generic handler persisted %s", key)
		}
	}
}

func TestAccountBackupCardTimesOnly(t *testing.T) {
	dir := t.TempDir()
	e := newTestEnvWith(t, func(c *config.Config) { c.Backup.Dir = dir })

	// Simulate a completed run + an error status the way the runner records
	// them; the account page must show the time but never the status or dir.
	set := settings.NewService(e.st)
	ctx := context.Background()
	if err := set.SetInt(ctx, settings.BackupLastRunMS, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := set.SetString(ctx, settings.BackupLastStatus, "error: disk full (secret detail)"); err != nil {
		t.Fatal(err)
	}

	e.login(userEmail, userPass)
	_, body := e.get("/account")
	if !strings.Contains(body, "Server backups") || !strings.Contains(body, "Last backup:") {
		t.Fatalf("account page missing backup card")
	}
	if !strings.Contains(body, "UTC") {
		t.Errorf("account card shows no time")
	}
	for _, leak := range []string{"disk full", "secret detail", dir, "error:"} {
		if strings.Contains(body, leak) {
			t.Errorf("account page leaks admin-only detail %q", leak)
		}
	}

	// With backups unavailable the card disappears entirely.
	e.handler.backupNow = nil
	_, body = e.get("/account")
	if strings.Contains(body, "Server backups") {
		t.Errorf("account page shows backup card when backups unavailable")
	}
}
