package exams

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestV2SQLImportPagesAndDelta(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	ctx := context.Background()
	id := UUID()
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	rows := make([]ImportRow, 5000)
	for i := range rows {
		input, _ := json.Marshal(map[string]any{"account_id": int64(9007199254740993), "text": fmt.Sprintf("Question %d %s", i, strings.Repeat("x", 300))})
		rows[i] = ImportRow{RowID: fmt.Sprintf("r%d", i), SourceRow: i + 2, Input: input, Errors: []string{}, PrivilegeBaselineVersion: ptr(18), PrivilegeBaselineAccountID: 123}
		if i%10 == 0 {
			rows[i].Errors = []string{"invalid_question"}
		}
		if i%50 == 0 {
			rows[i].Excluded = true
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "INSERT INTO exams_imports_v1(id,organization_id,division_id,account_id,exam_id,kind,revision,state,rows_json,expires_at,source_filename,source_hash) VALUES(?,?,?,?,?,'questions',1,'editable',?,?,?,?)", id, f.e.OrganizationID, 1, f.admin.AccountID, f.e.ID, importRowsV2Marker, expires, "synthetic-5000.csv", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err = saveImportRowsV2(ctx, tx, id, 1, rows); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Logf("5000-row normalized preview write: %s", time.Since(started))
	server := &Server{DB: db}
	req := httptest.NewRequest("GET", "/preview", nil)
	for _, page := range []ImportPage{{Limit: 25}, {Limit: 25, Offset: 2475}, {Limit: 25, OnlyErrors: true}, {Limit: 25, OnlyErrors: true, Offset: 395}, {Limit: 25, Offset: 6000}} {
		want, er := importPreview(id, 1, "editable", "questions", f.e, f.admin, f.p, rows, expires, "synthetic-5000.csv", strings.Repeat("a", 64), nil, page)
		if er != nil {
			t.Fatal(er)
		}
		started = time.Now()
		got, er := server.importPageV2(req, f.admin, f.p, f.e, "questions", id, page)
		if er != nil {
			t.Fatal(er)
		}
		t.Logf("preview page offset=%d errors=%t: %s", page.Offset, page.OnlyErrors, time.Since(started))
		if got.Total != want.Total || got.Summary != want.Summary || got.ValidationHash != want.ValidationHash || got.HasMore != want.HasMore || got.Offset != want.Offset || len(got.Rows) != len(want.Rows) {
			t.Fatalf("page contract mismatch: %+v / %+v", got.Summary, want.Summary)
		}
		for i, row := range got.Rows {
			if row.RowID != want.Rows[i].RowID || row.PrivilegeBaselineVersion != nil || row.PrivilegeBaselineAccountID != 0 || !strings.Contains(string(row.Input), "9007199254740993") {
				t.Fatal("row identity, privacy or integer precision lost")
			}
		}
		raw, _ := json.Marshal(got)
		if len(raw) > 22000 {
			t.Fatalf("page response unexpectedly large: %d", len(raw))
		}
	}
	loaded, err := loadImportRowsV2(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := importValidationHash(rows)
	after, _ := importValidationHash(loaded)
	if len(loaded) != 5000 || before != after || loaded[0].PrivilegeBaselineVersion == nil {
		t.Fatal("full storage roundtrip lost canonical hash/private CAS data")
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	loaded[4999].Input = json.RawMessage(`{"text":"Corrected","account_id":9007199254740993}`)
	if err = saveImportRowsV2(ctx, tx, id, 2, loaded); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, "UPDATE exams_imports_v1 SET revision=2 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	stale := int64(1)
	if _, err = server.importPageV2(req, f.admin, f.p, f.e, "questions", id, ImportPage{Limit: 25, ExpectedRevision: &stale}); err == nil {
		t.Fatal("stale revision accepted")
	}
	got, err := server.importPageV2(req, f.admin, f.p, f.e, "questions", id, ImportPage{Limit: 25, Offset: 4990})
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.ValidationHash == before || len(got.Rows) != 10 || !strings.Contains(string(got.Rows[9].Input), "Corrected") {
		t.Fatal("changed row or global hash not updated")
	}
	// A row outside this page is deliberately unreadable as an ImportRow. A paged
	// query succeeds, proving it does not hydrate the remaining 4975 rows.
	if _, err = db.ExecContext(ctx, `UPDATE exam_import_rows_v2 SET data='{"row_id":7}' WHERE session_id=? AND row_id='r4999'`, id); err != nil {
		t.Fatal(err)
	}
	if _, err = server.importPageV2(req, f.admin, f.p, f.e, "questions", id, ImportPage{Limit: 25}); err != nil {
		t.Fatal("page decoded a row outside its range", err)
	}
	if _, err = server.importPageV2(req, f.admin, f.p, f.e, "questions", id, ImportPage{Limit: 25, Offset: 4990}); err == nil {
		t.Fatal("corrupt requested row silently ignored")
	}
	// A replay of a committed import requires its receipt, not another read or
	// external validation of the original 5000 rows.
	if _, err = db.ExecContext(ctx, `UPDATE exams_imports_v1 SET state='committed',result='{"applied":5000}' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	post := httptest.NewRequest("POST", "/preview/commit", nil)
	session, err := loadImportSession(post, db, f.admin, f.p, f.e.ID, "questions", id, false)
	if err != nil || !normalizedImportRows(session.Rows) || session.State != "committed" {
		t.Fatalf("committed replay decoded original rows: %v", err)
	}
	other := f.admin
	other.AccountID++
	if _, err = server.importPageV2(req, other, f.p, f.e, "questions", id, ImportPage{Limit: 25}); err != Missing {
		t.Fatalf("session leaked across accounts: %v", err)
	}
	if _, err = db.ExecContext(ctx, "UPDATE exams_imports_v1 SET expires_at=? WHERE id=?", time.Now().Add(-time.Hour), id); err != nil {
		t.Fatal(err)
	}
	if _, err = server.importPageV2(req, f.admin, f.p, f.e, "questions", id, ImportPage{Limit: 25}); err == nil {
		t.Fatal("expired session accessible")
	}
	if _, err = db.ExecContext(ctx, "DELETE FROM exams_imports_v1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"exam_import_rows_v2", "exam_import_metadata_v2"} {
		var n int
		if err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE session_id=?", id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("cascade cleanup %s: count=%d err=%v", table, n, err)
		}
	}
}
