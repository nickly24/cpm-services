package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func migrationSeedAux(t *testing.T, db *sql.DB, f *domainFixture) (string, string, []ImportRow) {
	t.Helper()
	rows := make([]ImportRow, 237)
	for i := range rows {
		rows[i] = ImportRow{RowID: fmt.Sprintf("row-%d", i+2), SourceRow: i + 2, Input: json.RawMessage(`{"studentId":9007199254740993,"partCode":"A","questionText":"Synthetic migration question"}`), Errors: []string{}, PrivilegeBaselineVersion: ptr(11), PrivilegeBaselineAccountID: 11}
		if i%17 == 0 {
			rows[i].Errors = []string{"synthetic error"}
		}
		if i%19 == 0 {
			rows[i].Excluded = true
		}
	}
	raw, _ := json.Marshal(rows)
	legacy, normalized := UUID(), UUID()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{legacy, normalized} {
		body := raw
		if id == normalized {
			body = importRowsV2Marker
		}
		_, err = tx.Exec(`INSERT INTO exams_imports_v1(id,organization_id,division_id,account_id,exam_id,kind,revision,state,rows_json,expires_at,source_filename,source_hash) VALUES(?,?,?,?,?,'questions',7,'editable',?,?,'synthetic.xlsx',?)`, id, f.e.OrganizationID, 1, 31, f.e.ID, body, time.Now().UTC().Add(time.Hour), strings.Repeat("a", 64))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = saveImportRowsV2(context.Background(), tx, normalized, 7, rows); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`INSERT INTO exams_training_progress_v1(organization_id,division_id,account_id,exam_id,question_id,fingerprint) VALUES(?,1,11,?,101,?)`, f.e.OrganizationID, f.e.ID, strings.Repeat("b", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`INSERT INTO exams_training_settings_v1(organization_id,division_id,account_id,exam_id,part_id,settings) VALUES(?,1,11,?,0,'{"random":true}')`, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	for _, age := range []time.Duration{time.Hour, 8 * 24 * time.Hour} {
		if _, err = tx.Exec(`INSERT INTO exams_receipts_v1(organization_id,account_id,idempotency_key,division_id,request_hash,response,status_code,created_at) VALUES(?,31,?,1,?,'{"preserved":true}',200,?)`, f.e.OrganizationID, UUID(), strings.Repeat("c", 64), time.Now().UTC().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return legacy, normalized, rows
}

func TestMigrationManagerSQLFlowResumeAndAuxiliary(t *testing.T) {
	db := v2TestDB(t)
	ctx := context.Background()
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%t", compact), func(t *testing.T) {
			f := migrationSeedLegacyTest(t, db, "classic", compact)
			// JSON vote timestamps retain nanoseconds while the indexed MySQL
			// DATETIME(6) column deliberately stores microsecond precision.
			for ai := range f.e.Divisions[1].Attempts {
				for pi := range f.e.Divisions[1].Attempts[ai].Presented {
					for ri := range f.e.Divisions[1].Attempts[ai].Presented[pi].Rounds {
						round := &f.e.Divisions[1].Attempts[ai].Presented[pi].Rounds[ri]
						for account, at := range round.VoteTimes {
							round.VoteTimes[account] = at.Add(123456789 * time.Nanosecond)
						}
					}
				}
			}
			if _, err := db.Exec("UPDATE exams_catalog_v1 SET document=? WHERE organization_id=? AND id=?", migrationFixtureWire(t, f.e, compact), f.e.OrganizationID, f.e.ID); err != nil {
				t.Fatal(err)
			}
			legacy, normalized, originalRows := migrationSeedAux(t, db, f)
			m := MigrationManager{DB: db, BatchSize: 31}
			inspect, err := m.Inspect(ctx, f.e.OrganizationID, f.e.ID)
			if err != nil || !inspect.DryRun || inspect.ActiveStorage != "LEGACY" {
				t.Fatalf("inspect %v %v", inspect, err)
			}
			s, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
			if err != nil {
				t.Fatal(err)
			}
			again, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
			if err != nil || again.RunID != s.RunID {
				t.Fatal("freeze replay", err)
			}
			if _, err = m.Activate(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil {
				t.Fatal("activated unverified source")
			}
			hook := errors.New("synthetic crash after committed batch")
			seen := 0
			m.AfterBatch = func(MigrationCheckpoint) error {
				seen++
				if seen == 4 {
					return hook
				}
				return nil
			}
			if _, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID); !errors.Is(err, hook) {
				t.Fatalf("fault not injected: %v", err)
			}
			progress, err := m.Status(ctx, s.OrganizationID, s.ExamID)
			if err != nil || progress.Checkpoints != 4 {
				t.Fatalf("checkpoint %v %v", progress, err)
			}
			m.AfterBatch = nil
			m.BatchSize = 999 // Resume uses original pinned batch size.
			s, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID)
			if err != nil {
				t.Fatal(err)
			}
			checkpoints := s.Checkpoints
			s, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID)
			if err != nil || s.Checkpoints != checkpoints {
				t.Fatal("copy duplicated progress", err)
			}
			var raw []byte
			if err = db.QueryRow("SELECT rows_json FROM exams_imports_v1 WHERE id=?", legacy).Scan(&raw); err != nil || normalizedImportRows(raw) {
				t.Fatal("copy changed original import marker")
			}
			// Unrelated receipts may be added, and already expired successful bodies
			// may retire, without extending their original replay lifetime.
			if _, err = db.Exec(`INSERT INTO exams_receipts_v1(organization_id,account_id,idempotency_key,division_id,request_hash,response,status_code) VALUES(?,99,?,1,?,'{}',200)`, s.OrganizationID, UUID(), strings.Repeat("d", 64)); err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("UPDATE exams_receipts_v1 SET response=NULL,status_code=410 WHERE organization_id=? AND created_at<?", s.OrganizationID, time.Now().UTC().Add(-7*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			s, err = m.Verify(ctx, s.OrganizationID, s.ExamID, s.RunID)
			if err != nil || s.Status != "VERIFIED" {
				t.Fatal("verify", err)
			}
			if owner, _ := V2ReadStorage(ctx, db, s.OrganizationID, s.ExamID); owner != "LEGACY" {
				t.Fatal("verify activated reader")
			}
			s, err = m.Activate(ctx, s.OrganizationID, s.ExamID, s.RunID)
			if err != nil || s.Status != "ACTIVATED" {
				t.Fatal("activate", err)
			}
			if _, err = m.Activate(ctx, s.OrganizationID, s.ExamID, s.RunID); err != nil {
				t.Fatal("activation replay", err)
			}
			for _, id := range []string{legacy, normalized} {
				if err = db.QueryRow("SELECT rows_json FROM exams_imports_v1 WHERE id=?", id).Scan(&raw); err != nil || !normalizedImportRows(raw) {
					t.Fatal("import marker not activated", err)
				}
				got, er := loadImportRowsV2(ctx, db, id)
				if er != nil || len(got) != len(originalRows) || got[0].PrivilegeBaselineVersion == nil || !strings.Contains(string(got[0].Input), "9007199254740993") {
					t.Fatal("import private CAS or precision lost", er)
				}
			}
			loaded, err := load(ctx, db, s.OrganizationID, s.ExamID, false)
			if err != nil {
				t.Fatal(err)
			}
			hash, err := MigrationBusinessHash(loaded)
			if err != nil || hash != s.BusinessHash {
				t.Fatal("activated state differs", err)
			}
			for _, operation := range []func(context.Context, int64, int64, string) (MigrationStatus, error){m.Copy, m.Abort} {
				if _, err = operation(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil {
					t.Fatal("active V2 was overwritten or rolled back")
				}
			}
			var n int
			for _, table := range []string{"exams_source_v1", "exams_outbox_v1"} {
				if err = db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE organization_id=?", s.OrganizationID).Scan(&n); err != nil || n != 0 {
					t.Fatal("migration emitted business event", err)
				}
			}
		})
	}
}

func TestMigrationManagerSQLAbortAndTamper(t *testing.T) {
	db := v2TestDB(t)
	ctx := context.Background()
	f := migrationSeedLegacyTest(t, db, "classic", false)
	legacy, normalized, _ := migrationSeedAux(t, db, f)
	m := MigrationManager{DB: db, BatchSize: 50}
	s, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	s, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE exam_attempts_v2 SET status='completed' WHERE organization_id=? AND exam_id=? AND status='in_progress'", s.OrganizationID, s.ExamID); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Verify(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil {
		t.Fatal("tampered indexed column accepted")
	}
	if _, err = m.Activate(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil {
		t.Fatal("tampered state activated")
	}
	s, err = m.Abort(ctx, s.OrganizationID, s.ExamID, s.RunID)
	if err != nil || s.Status != "ABORTED" {
		t.Fatal(err)
	}
	if _, err = m.Abort(ctx, s.OrganizationID, s.ExamID, s.RunID); err != nil {
		t.Fatal("abort replay", err)
	}
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_headers_v2 WHERE organization_id=? AND exam_id=?", s.OrganizationID, s.ExamID).Scan(&count); err != nil || count != 0 {
		t.Fatal("aborted shadow retained", err)
	}
	var raw []byte
	_ = db.QueryRow("SELECT rows_json FROM exams_imports_v1 WHERE id=?", legacy).Scan(&raw)
	if normalizedImportRows(raw) {
		t.Fatal("abort changed legacy preview")
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_import_rows_v2 WHERE session_id=?", legacy).Scan(&count); err != nil || count != 0 {
		t.Fatal("legacy shadow not removed", err)
	}
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_import_rows_v2 WHERE session_id=?", normalized).Scan(&count); err != nil || count != 237 {
		t.Fatal("existing normalized rows lost", err)
	}
	next, err := m.Freeze(ctx, s.OrganizationID, s.ExamID)
	if err != nil || next.RunID == s.RunID {
		t.Fatal("new run after abort", err)
	}
	if _, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil {
		t.Fatal("stale run accepted")
	}
}

func TestMigrationManagerSQLNormalizedPrivateBaselineTamper(t *testing.T) {
	db := v2TestDB(t)
	ctx := context.Background()
	f := migrationSeedLegacyTest(t, db, "classic", true)
	_, normalized, rows := migrationSeedAux(t, db, f)
	m := MigrationManager{DB: db, BatchSize: 100}
	s, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	s, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID)
	if err != nil {
		t.Fatal(err)
	}
	rows[0].PrivilegeBaselineVersion = ptr(999)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = saveImportRowsV2(ctx, tx, normalized, 7, rows); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Verify(ctx, s.OrganizationID, s.ExamID, s.RunID); err == nil || err.Error() != "migration_imports_changed" {
		t.Fatalf("private baseline mutation escaped source digest: %v", err)
	}
}

func TestMigrationManagerSQLOutsideFlow(t *testing.T) {
	db := v2TestDB(t)
	ctx := context.Background()
	for _, compact := range []bool{false, true} {
		f := migrationSeedLegacyTest(t, db, "outside_lms", compact)
		m := MigrationManager{DB: db, BatchSize: 2}
		s, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range []func(context.Context, int64, int64, string) (MigrationStatus, error){m.Copy, m.Verify, m.Activate} {
			s, err = op(ctx, s.OrganizationID, s.ExamID, s.RunID)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMigrationManagerSQLLargeBatches(t *testing.T) {
	db := v2TestDB(t)
	ctx := context.Background()
	f := migrationSeedLegacyTest(t, db, "classic", true)
	for len(f.e.Questions) < 5000 {
		f.e.Questions = append(f.e.Questions, Question{ID: f.e.Alloc(), PartID: f.e.Parts[0].ID, Text: strings.Repeat("Synthetic question ", 70), Answer: strings.Repeat("Synthetic answer ", 50), Revision: 1})
	}
	raw := migrationFixtureWire(t, f.e, true)
	if _, err := db.Exec("UPDATE exams_catalog_v1 SET document=?,next_id=? WHERE organization_id=? AND id=?", raw, f.e.NextID, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	batches := 0
	m := MigrationManager{DB: db, BatchSize: 73, AfterBatch: func(cp MigrationCheckpoint) error {
		batches++
		if cp.Rows > 73 {
			t.Fatal("unbounded copy batch")
		}
		return nil
	}}
	s, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s, err = m.Copy(ctx, s.OrganizationID, s.ExamID, s.RunID)
	copyTime := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	s, err = m.Verify(ctx, s.OrganizationID, s.ExamID, s.RunID)
	verifyTime := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	s, err = m.Activate(ctx, s.OrganizationID, s.ExamID, s.RunID)
	activateTime := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if batches < 70 {
		t.Fatal("large dataset did not exercise checkpoints")
	}
	t.Logf("synthetic document=%d bytes questions=5000 batches=%d copy=%v verify=%v activate_with_full_reverify=%v", len(raw), batches, copyTime, verifyTime, activateTime)
}
