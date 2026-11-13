package exams

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type migrationFreezeOutcome struct {
	state MigrationStatus
	err   error
}

func migrationFreezeAsync(ctx context.Context, m *MigrationManager, org, id int64) <-chan migrationFreezeOutcome {
	done := make(chan migrationFreezeOutcome, 1)
	go func() { s, err := m.Freeze(ctx, org, id); done <- migrationFreezeOutcome{s, err} }()
	return done
}

// Observe only this fixture's uncommitted route to establish the exact test
// interleaving: Freeze has materialized its gate and is waiting on the catalog.
func migrationWaitForUncommittedRoute(t *testing.T, db *sql.DB, org, id int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	observer, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadUncommitted, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Rollback()
	for {
		var n int
		err = observer.QueryRowContext(ctx, "SELECT COUNT(*) FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", org, id).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("freeze never materialized route")
		case <-time.After(5 * time.Millisecond):
		}
	}
}
func TestMigrationGateSQLFirstFreezeDrainsLegacyWriter(t *testing.T) {
	db := v2TestDB(t)
	f := migrationSeedLegacyTest(t, db, "classic", false)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	writer, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	mode, err := v2Gate(ctx, writer, f.e.OrganizationID, f.e.ID, false)
	if err != nil || mode != "LEGACY" {
		t.Fatal(mode, err)
	}
	e, err := load(ctx, writer, f.e.OrganizationID, f.e.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	m := MigrationManager{DB: db}
	done := migrationFreezeAsync(ctx, &m, e.OrganizationID, e.ID)
	migrationWaitForUncommittedRoute(t, db, e.OrganizationID, e.ID)
	select {
	case got := <-done:
		t.Fatalf("freeze passed in-flight catalog writer: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	e.Name = "Synthetic final write before freeze"
	e.Revision++
	if err = save(ctx, writer, e); err != nil {
		t.Fatal(err)
	}
	if err = writer.Commit(); err != nil {
		t.Fatal(err)
	}
	var frozen MigrationStatus
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		frozen = got.state
	case <-ctx.Done():
		t.Fatal("freeze did not resume")
	}
	if frozen.SourceRevision != e.Revision {
		t.Fatal("freeze lost last committed writer revision")
	}
	raw, next, _, err := migrationSource(ctx, db, e.OrganizationID, e.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if frozen.SourceHash != migrationHash(raw) {
		t.Fatal("freeze captured stale source")
	}
	_, validation, err := ValidateMigrationSource(raw, next, e.Revision, e.OrganizationID, e.ID)
	if err != nil || validation.BusinessHash != frozen.BusinessHash {
		t.Fatal("freeze captured different business state", err)
	}
	t.Log("first freeze waited on missing-route legacy writer and captured its final committed revision")
}

func migrationSourceEvidence(t *testing.T, db *sql.DB, org int64) []byte {
	t.Helper()
	parts := [][]byte{}
	for _, query := range []string{"SELECT JSON_ARRAY(division_id,revision) FROM exams_source_v1 WHERE organization_id=? ORDER BY division_id", "SELECT JSON_ARRAY(id,division_id,source_revision,envelope,published_at,created_at) FROM exams_outbox_v1 WHERE organization_id=? ORDER BY id"} {
		rows, err := db.Query(query, org)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var raw []byte
			if err = rows.Scan(&raw); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			parts = append(parts, raw)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, []byte("/"))
	}
	raw, _ := json.Marshal(parts)
	return raw
}
func migrationSnapshotHTTP(t *testing.T, s *Server, org int64) []byte {
	t.Helper()
	url := fmt.Sprintf("/internal/exams/rating-snapshot?organization_id=%d&division_ids=1,2&date_from=2026-01-01&date_to=2026-12-31&as_of=2026-11-14T00:00:00Z", org)
	r := httptest.NewRequest("GET", url, nil)
	r.Header.Set("X-Service-Key", s.InternalKey)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("source snapshot: %d %s", w.Code, w.Body.String())
	}
	return append([]byte(nil), w.Body.Bytes()...)
}
func TestMigrationGateSQLCommandsAndSourceRemainStable(t *testing.T) {
	db := v2TestDB(t)
	f := migrationSeedLegacyTest(t, db, "classic", true)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = sourceChange(ctx, tx, f.e, []int64{1, 2}, "synthetic_existing_event"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db, InternalKey: strings.Repeat("synthetic-key", 4), Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
	baseline := migrationSourceEvidence(t, db, f.e.OrganizationID)
	snapshot := migrationSnapshotHTTP(t, s, f.e.OrganizationID)
	var envelope map[string]any
	if err = json.Unmarshal(snapshot, &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope["data"].(map[string]any)["snapshot"].(map[string]any)["results"].([]any)) == 0 {
		t.Fatal("fixture must exercise real results")
	}
	m := MigrationManager{DB: db, BatchSize: 17}
	state, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	frozenSource, _, _, err := migrationSource(ctx, db, f.e.OrganizationID, f.e.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	active := &f.e.Divisions[1].Attempts[1]
	question := currentQuestion(active)
	round := question.Rounds[len(question.Rounds)-1]
	for _, mode := range []string{"FROZEN", "COPYING", "VERIFIED"} {
		requests := []struct {
			actor        Actor
			method, path string
			body         any
		}{
			{f.x3, "POST", fmt.Sprintf("/v1/exams/%d/attempts/%d/vote", f.e.ID, active.ID), map[string]any{"presented_question_id": question.ID, "round_id": round.ID, "value": .5}},
			{f.admin, "PUT", fmt.Sprintf("/v1/exams/%d/config", f.e.ID), map[string]any{"expected_revision": f.e.Divisions[1].Config.Revision}},
			{f.admin, "PUT", fmt.Sprintf("/v1/exams/%d/training", f.e.ID), map[string]any{"training_enabled": true}},
		}
		for _, tc := range requests {
			s.Deps = &performanceIdentity{actor: tc.actor, members: f.p.Members}
			body, _ := json.Marshal(tc.body)
			r := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(body))
			r.Header.Set("Idempotency-Key", UUID())
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != 503 || !strings.Contains(w.Body.String(), "exam_migrating") || w.Header().Get("Retry-After") != "2" {
				t.Fatalf("%s writer %s: %d %s retry=%s", mode, tc.path, w.Code, w.Body.String(), w.Header().Get("Retry-After"))
			}
		}
		if !bytes.Equal(snapshot, migrationSnapshotHTTP(t, s, f.e.OrganizationID)) {
			t.Fatalf("source snapshot changed in %s", mode)
		}
		switch mode {
		case "FROZEN":
			state, err = m.Copy(ctx, state.OrganizationID, state.ExamID, state.RunID)
		case "COPYING":
			state, err = m.Verify(ctx, state.OrganizationID, state.ExamID, state.RunID)
		case "VERIFIED":
			state, err = m.Activate(ctx, state.OrganizationID, state.ExamID, state.RunID)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(snapshot, migrationSnapshotHTTP(t, s, f.e.OrganizationID)) {
		t.Fatal("fixed-as-of public source snapshot changed at cutover")
	}
	if !bytes.Equal(baseline, migrationSourceEvidence(t, db, f.e.OrganizationID)) {
		t.Fatal("migration changed pre-existing source counters/outbox")
	}
	finalSource, _, _, err := migrationSource(ctx, db, f.e.OrganizationID, f.e.ID, false)
	if err != nil || !bytes.Equal(frozenSource, finalSource) {
		t.Fatal("migration rewrote archived source", err)
	}
	var receipts int
	if err = db.QueryRow("SELECT COUNT(*) FROM exams_receipts_v1 WHERE organization_id=?", f.e.OrganizationID).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatal("frozen writers created receipts", err)
	}
	t.Log("vote/config/training rejected across all frozen phases; existing source events/counters and fixed-as-of source API stayed byte-identical after activation")
}

func TestMigrationGateSQLRetentionFirstFreezeRace(t *testing.T) {
	db := v2TestDB(t)
	f := migrationSeedLegacyTest(t, db, "classic", false)
	ctx := context.Background()
	session := UUID()
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec("INSERT INTO exams_imports_v1(id,organization_id,division_id,account_id,exam_id,kind,rows_json,expires_at) VALUES(?,?,?,?,?,'questions','[]',?)", session, f.e.OrganizationID, 1, f.admin.AccountID, f.e.ID, old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec("DELETE FROM exams_imports_v1 WHERE id=?", session) })
	retention, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer retention.Rollback()
	// This is exactly the old vulnerable interleaving: expiry already read an
	// absent route, then freeze captures the session before expiry resumes.
	mode, err := v2Gate(ctx, retention, f.e.OrganizationID, f.e.ID, false)
	if err != nil || mode != "LEGACY" {
		t.Fatal(mode, err)
	}
	m := MigrationManager{DB: db}
	state, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := retentionLegacyFence(ctx, retention, f.e.OrganizationID, f.e.ID)
	if err != nil || allowed {
		t.Fatal("late expiry crossed the first freeze", err)
	}
	if err = retention.Commit(); err != nil {
		t.Fatal(err)
	}
	deleted, err := cleanupImportSessions(ctx, db, old.Add(time.Second), 1000)
	if err != nil || deleted != 0 {
		t.Fatal("frozen retention deleted captured preview", deleted, err)
	}
	state, err = m.Copy(ctx, state.OrganizationID, state.ExamID, state.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Verify(ctx, state.OrganizationID, state.ExamID, state.RunID); err != nil {
		t.Fatal("captured import changed during expiry race", err)
	}
	t.Log("expiry that saw absent route before freeze rechecks admission under catalog fence and preserves captured import")
}
