package exams

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestV2SQLIndependentAttemptLocks(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.start(t)
	first := f.p.AttemptID
	f.p.Members[12] = Member{AccountID: 12, FullName: "Second synthetic student", Role: "student", Active: true, DivisionIDs: []int64{1}}
	result := f.cmd(t, f.admin, "assignment-create", map[string]any{"student_account_id": 12, "commission_id": f.commission})
	f.p.AssignmentID = result["assignment"].(Assignment).ID
	f.start(t)
	second := f.p.AttemptID
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = v2Gate(context.Background(), tx, f.e.OrganizationID, f.e.ID, true); err != nil {
		t.Fatal(err)
	}
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db, Deps: &performanceIdentity{actor: f.x1, members: f.p.Members}}
	type outcome struct {
		code int
		body []byte
	}
	send := func(aid int64, key string) <-chan outcome {
		out := make(chan outcome, 1)
		at := &f.e.Divisions[1].Attempts[attemptIndex(f.e.Divisions[1], aid)]
		q := currentQuestion(at)
		round := q.Rounds[len(q.Rounds)-1]
		body, _ := json.Marshal(map[string]any{"presented_question_id": q.ID, "round_id": round.ID, "value": 1})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := httptest.NewRequest("POST", fmt.Sprintf("/v1/exams/%d/attempts/%d/vote", f.e.ID, aid), bytes.NewReader(body)).WithContext(ctx)
			req.Header.Set("Idempotency-Key", key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			out <- outcome{w.Code, w.Body.Bytes()}
		}()
		return out
	}
	locked, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Rollback()
	var id int64
	if err = locked.QueryRow("SELECT id FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND division_id=1 AND id=? FOR UPDATE", f.e.OrganizationID, f.e.ID, first).Scan(&id); err != nil {
		t.Fatal(err)
	}
	pending := send(first, UUID())
	// Let the first command reach the lock; it must remain pending until release.
	select {
	case got := <-pending:
		t.Fatalf("locked attempt returned early: %d", got.code)
	case <-time.After(100 * time.Millisecond):
	}
	key := UUID()
	started := time.Now()
	independent := send(second, key)
	var got outcome
	select {
	case got = <-independent:
	case <-time.After(2 * time.Second):
		t.Fatal("another student's vote blocked on the locked attempt")
	}
	if got.code != 200 {
		t.Fatalf("independent vote failed: %d %s", got.code, got.body)
	}
	t.Logf("vote B completed while attempt A was exclusively locked: %s", time.Since(started))
	select {
	case <-pending:
		t.Fatal("attempt A lock ignored")
	default:
	}
	if err = locked.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case got = <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("attempt A did not resume after release")
	}
	if got.code != 200 {
		t.Fatalf("resumed vote failed: %d %s", got.code, got.body)
	}
	// Concurrent retries of an acknowledged command return the identical receipt.
	a, b := send(second, key), send(second, key)
	ra, rb := <-a, <-b
	if ra.code != 200 || rb.code != 200 || !bytes.Equal(ra.body, rb.body) {
		t.Fatal("concurrent retries diverged")
	}
	var count int
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_votes_v2 WHERE organization_id=? AND exam_id=? AND attempt_id=?", f.e.OrganizationID, f.e.ID, second).Scan(&count); err != nil || count != 1 {
		t.Fatalf("replay duplicated vote: %d %v", count, err)
	}
}
