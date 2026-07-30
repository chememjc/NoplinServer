package audit

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
)

func newTestLogger(t *testing.T) (*Logger, store.Store) {
	t.Helper()
	d, err := db.OpenSQLite(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := sqldb.New(d)
	t.Cleanup(func() { st.Close() })
	return New(st, slog.Default()), st
}

func TestExportAndDeleteThrough(t *testing.T) {
	a, st := newTestLogger(t)
	ctx := context.Background()

	times := []int64{100, 200, 300, 900}
	for _, ct := range times {
		e := &model.AuditEntry{ActorUserID: "u1", ActorEmail: "a@x", Action: "login.success", Detail: "d", IP: "1.2.3.4", CreatedTime: ct}
		if err := st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, e) }); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	var buf strings.Builder
	count, maxID, err := a.Export(ctx, 500, &buf)
	if err != nil || count != 3 {
		t.Fatalf("Export count=%d maxID=%d err=%v", count, maxID, err)
	}

	// Every line is a parseable AuditEntry, oldest first, all fields intact.
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	var lines []model.AuditEntry
	for sc.Scan() {
		var e model.AuditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("bad JSONL line %q: %v", sc.Text(), err)
		}
		lines = append(lines, e)
	}
	if len(lines) != 3 || lines[0].CreatedTime != 100 || lines[2].CreatedTime != 300 {
		t.Fatalf("archive contents wrong: %+v", lines)
	}
	if lines[2].ID != maxID {
		t.Fatalf("maxID %d != last archived id %d", maxID, lines[2].ID)
	}
	if lines[0].ActorEmail != "a@x" || lines[0].IP != "1.2.3.4" || lines[0].Detail != "d" {
		t.Fatalf("fields lost in archive: %+v", lines[0])
	}

	n, err := a.DeleteThrough(ctx, 500, maxID)
	if err != nil || n != 3 {
		t.Fatalf("DeleteThrough n=%d err=%v", n, err)
	}
	left, err := a.Query(ctx, store.AuditFilter{Limit: 10})
	if err != nil || len(left) != 1 || left[0].CreatedTime != 900 {
		t.Fatalf("survivors = %+v err=%v", left, err)
	}
}

func TestDeleteThroughBatches(t *testing.T) {
	old := deleteBatch
	deleteBatch = 3
	t.Cleanup(func() { deleteBatch = old })

	a, st := newTestLogger(t)
	ctx := context.Background()
	// Ten old rows + one new; batch size 3 forces four delete rounds.
	for i := 1; i <= 10; i++ {
		e := &model.AuditEntry{Action: "login.success", CreatedTime: int64(i)}
		if err := st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, e) }); err != nil {
			t.Fatal(err)
		}
	}
	newRow := &model.AuditEntry{Action: "login.success", CreatedTime: 999}
	if err := st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, newRow) }); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	count, maxID, err := a.Export(ctx, 500, &buf)
	if err != nil || count != 10 {
		t.Fatalf("export count=%d err=%v", count, err)
	}
	n, err := a.DeleteThrough(ctx, 500, maxID)
	if err != nil || n != 10 {
		t.Fatalf("DeleteThrough n=%d err=%v", n, err)
	}
	left, err := a.Query(ctx, store.AuditFilter{Limit: 20})
	if err != nil || len(left) != 1 || left[0].CreatedTime != 999 {
		t.Fatalf("survivors = %+v err=%v", left, err)
	}
}

// A maxID below some old rows' ids must cap the delete — rows above the
// export ceiling survive even in the batched path.
func TestDeleteThroughHonorsMaxID(t *testing.T) {
	old := deleteBatch
	deleteBatch = 2
	t.Cleanup(func() { deleteBatch = old })

	a, st := newTestLogger(t)
	ctx := context.Background()
	var ids []int64
	for i := 1; i <= 6; i++ {
		e := &model.AuditEntry{Action: "login.success", CreatedTime: int64(i)}
		if err := st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, e) }); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.Read().AuditBefore(ctx, 500, 0, 10)
	if err != nil || len(rows) != 6 {
		t.Fatalf("seed rows = %+v err=%v", rows, err)
	}
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	// Cap at the fourth row's id: exactly four deletions, two survivors.
	n, err := a.DeleteThrough(ctx, 500, ids[3])
	if err != nil || n != 4 {
		t.Fatalf("DeleteThrough n=%d err=%v", n, err)
	}
	left, _ := a.Query(ctx, store.AuditFilter{Limit: 20})
	if len(left) != 2 || left[0].ID != ids[5] || left[1].ID != ids[4] {
		t.Fatalf("survivors = %+v", left)
	}
}

func TestExportNothingOld(t *testing.T) {
	a, _ := newTestLogger(t)
	var buf strings.Builder
	count, maxID, err := a.Export(context.Background(), 500, &buf)
	if err != nil || count != 0 || maxID != 0 || buf.Len() != 0 {
		t.Fatalf("empty export: count=%d maxID=%d len=%d err=%v", count, maxID, buf.Len(), err)
	}
}

func TestExportBatchesAcrossCursor(t *testing.T) {
	a, st := newTestLogger(t)
	ctx := context.Background()
	// More rows than one export batch to force cursor iteration.
	for i := 0; i < exportBatch+7; i++ {
		e := &model.AuditEntry{Action: "login.success", CreatedTime: int64(i + 1)}
		if err := st.WriteTx(ctx, func(q store.Q) error { return q.AppendAudit(ctx, e) }); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	var buf strings.Builder
	count, _, err := a.Export(ctx, int64(exportBatch+100), &buf)
	if err != nil || count != int64(exportBatch+7) {
		t.Fatalf("count=%d err=%v", count, err)
	}
	if got := strings.Count(buf.String(), "\n"); got != exportBatch+7 {
		t.Fatalf("line count %d", got)
	}
}
