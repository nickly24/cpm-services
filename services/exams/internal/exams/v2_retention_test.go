package exams

import (
	"context"
	"testing"
	"time"
)

func TestV2SQLFrozenPreviewSurvivesRetention(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	ctx := context.Background()
	id := UUID()
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, "INSERT INTO exams_imports_v1(id,organization_id,division_id,account_id,exam_id,kind,rows_json,expires_at) VALUES(?,?,?,?,?,'questions','[]',?)", id, f.e.OrganizationID, 1, f.admin.AccountID, f.e.ID, old); err != nil {
		t.Fatal(err)
	}
	route := func(mode string) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = SetV2Route(ctx, tx, f.e.OrganizationID, f.e.ID, mode); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	route("FROZEN")
	count, err := cleanupImportSessions(ctx, db, old.Add(time.Second), 1)
	if err != nil || count != 0 {
		t.Fatalf("frozen import expired: %d %v", count, err)
	}
	mode, err := V2ReadStorage(ctx, db, f.e.OrganizationID, f.e.ID)
	if err != nil || mode != "V2" {
		t.Fatal("freeze sent reads to old archive")
	}
	route("V2")
	count, err = cleanupImportSessions(ctx, db, old.Add(time.Second), 1)
	if err != nil || count != 1 {
		t.Fatalf("expiry after unfreeze: %d %v", count, err)
	}
}
