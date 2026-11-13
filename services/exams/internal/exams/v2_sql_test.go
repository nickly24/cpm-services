package exams

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func v2TestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := os.Getenv("CPM_EXAMS_V2_DSN_FILE")
	if path == "" {
		t.Skip("isolated V2 SQL suite; set CPM_EXAMS_V2_DSN_FILE")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("read DSN file")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || cfg.Net != "tcp" || !strings.HasPrefix(cfg.Addr, "127.0.0.1:") || !strings.HasPrefix(cfg.DBName, "exams_upgrade_") {
		t.Fatal("requires isolated loopback exams_upgrade_ schema")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal("open local DB")
	}
	db.SetMaxOpenConns(12)
	t.Cleanup(func() { db.Close() })
	return db
}
func v2SeedTest(t *testing.T, db *sql.DB) *domainFixture {
	t.Helper()
	f := fixtureDomain(t, "round_down")
	f.e.OrganizationID = time.Now().UnixNano()%100000000 + 800000000
	f.e.Name = "Synthetic relational exam"
	f.e.OwnerDivisionID = 1
	f.e.DirectionID = 7
	now := time.Now().UTC()
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	f.p.Now = now
	f.e.Divisions[1].Config.StartAt = &start
	f.e.Divisions[1].Config.EndAt = &end
	for id, m := range f.p.Members {
		m.DivisionIDs = []int64{1}
		f.p.Members[id] = m
	}
	for _, a := range []*Actor{&f.admin, &f.x1, &f.x2, &f.x3, &f.student} {
		a.OrganizationID = f.e.OrganizationID
		a.DivisionID = ptr(1)
		a.DivisionIDs = []int64{1}
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = create(ctx, tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = StoreV2Snapshot(ctx, tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = SetV2Route(ctx, tx, f.e.OrganizationID, f.e.ID, "V2"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tx, er := db.BeginTx(ctx, nil)
		if er != nil {
			return
		}
		defer tx.Rollback()
		_ = DeleteV2Snapshot(ctx, tx, f.e.OrganizationID, f.e.ID)
		_, _ = tx.Exec("DELETE FROM exams_catalog_v1 WHERE organization_id=? AND id=?", f.e.OrganizationID, f.e.ID)
		_, _ = tx.Exec("DELETE FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID)
		for _, table := range []string{"exams_receipts_v1", "exams_source_v1", "exams_outbox_v1"} {
			_, _ = tx.Exec("DELETE FROM "+table+" WHERE organization_id=?", f.e.OrganizationID)
		}
		_ = tx.Commit()
	})
	return f
}
func v2Request(t *testing.T, s *Server, method, path string, body any, key string) (map[string]any, int) {
	t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if method != "GET" {
		if key == "" {
			key = UUID()
		}
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	var v map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if w.Code >= 400 {
		t.Logf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		return v, w.Code
	}
	data, _ := v["data"].(map[string]any)
	return data, w.Code
}
func TestV2SQLConductAndIndependentOV(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	s1 := &Server{DB: db, Deps: &performanceIdentity{actor: f.x1, members: f.p.Members}}
	s2 := &Server{DB: db, Deps: &performanceIdentity{actor: f.x2, members: f.p.Members}}
	base := fmt.Sprintf("/v1/exams/%d", f.e.ID)
	ensure := base + fmt.Sprintf("/assignments/%d/attempts/ensure", f.assignment)
	out, code := v2Request(t, s1, "POST", ensure, map[string]any{"expected_history_generation": 1}, "")
	if code != 200 {
		t.Fatal(out)
	}
	at := out["attempt"].(map[string]any)
	aid := int64(at["id"].(float64))
	ap := base + fmt.Sprintf("/attempts/%d", aid)
	for _, s := range []*Server{s1, s2} {
		out, code = v2Request(t, s, "POST", ap+"/ready", map[string]any{}, "")
		if code != 200 {
			t.Fatal(out)
		}
		at = out["attempt"].(map[string]any)
	}
	out, code = v2Request(t, s1, "POST", ap+"/start", map[string]any{"expected_state_version": at["state_version"]}, "")
	if code != 200 {
		t.Fatal(out)
	}
	at = out["attempt"].(map[string]any)
	state := at["state_version"]
	out, code = v2Request(t, s1, "POST", ap+"/ov", map[string]any{"expected_ov_revision": 0, "ov_status": "remarks", "ov_comment": "Synthetic note"}, "")
	if code != 200 {
		t.Fatal(out)
	}
	at = out["attempt"].(map[string]any)
	if at["state_version"] != state {
		t.Fatal("OV changed conduct state")
	}
	// Three disputed rounds keep the full current-question vote guard while bounded DTOs hide old rounds.
	for i := 0; i < 3; i++ {
		q := at["current_question"].(map[string]any)
		rounds := q["rounds"].([]any)
		round := rounds[len(rounds)-1].(map[string]any)
		payload := map[string]any{"presented_question_id": q["id"], "round_id": round["id"], "value": 0}
		out, code = v2Request(t, s1, "POST", ap+"/vote", payload, "")
		if code != 200 {
			t.Fatal(out)
		}
		payload["value"] = 1
		out, code = v2Request(t, s2, "POST", ap+"/vote", payload, "")
		if code != 200 {
			t.Fatal(out)
		}
		at = out["attempt"].(map[string]any)
	}
	// Poll/workspace/OV must remain independent of historical rounds, unused bank
	// text and other pupils. Poisoned JSON is valid SQL JSON but cannot decode
	// into the domain struct; accidentally reading it makes these calls fail.
	func() {
		scope := []any{f.e.OrganizationID, f.e.ID}
		var oldRound, oldBank []byte
		var roundID, bankID int64
		if err := db.QueryRow("SELECT id,data FROM exam_rounds_v2 WHERE organization_id=? AND exam_id=? AND attempt_id=? ORDER BY round_no LIMIT 1", append(scope, aid)...).Scan(&roundID, &oldRound); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow("SELECT id,data FROM exam_questions_v2 WHERE organization_id=? AND exam_id=? ORDER BY id DESC LIMIT 1", scope...).Scan(&bankID, &oldBank); err != nil {
			t.Fatal(err)
		}
		poison := `{"id":"poison"}`
		for _, item := range []struct {
			table string
			id    int64
			old   []byte
		}{{"exam_rounds_v2", roundID, oldRound}, {"exam_questions_v2", bankID, oldBank}} {
			if _, err := db.Exec("UPDATE "+item.table+" SET data=? WHERE organization_id=? AND exam_id=? AND id=?", poison, f.e.OrganizationID, f.e.ID, item.id); err != nil {
				t.Fatal(err)
			}
			defer func(table string, id int64, old []byte) {
				_, err := db.Exec("UPDATE "+table+" SET data=? WHERE organization_id=? AND exam_id=? AND id=?", old, f.e.OrganizationID, f.e.ID, id)
				if err != nil {
					t.Error(err)
				}
			}(item.table, item.id, item.old)
		}
		_, err := db.Exec(`INSERT INTO exam_attempts_v2(organization_id,exam_id,division_id,id,assignment_id,student_account_id,history_generation,status,state_version,definition_key,ov_revision,position_no,data,data_hash) SELECT organization_id,exam_id,division_id,id+100000,assignment_id,student_account_id+100000,history_generation+1,status,state_version,definition_key,0,position_no+1,?,data_hash FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND id=?`, poison, f.e.OrganizationID, f.e.ID, aid)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Exec("DELETE FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND id=?", f.e.OrganizationID, f.e.ID, aid+100000)
		for _, path := range []string{"/state", "/workspace", ""} {
			began := time.Now()
			data, status := v2Request(t, s1, "GET", ap+path, nil, "")
			if status != 200 {
				t.Fatal(data)
			}
			if path == "/state" {
				if _, ok := data["current_question"]; ok {
					t.Fatal("state leaked workspace")
				}
			} else {
				if len(data["current_question"].(map[string]any)["rounds"].([]any)) > 2 {
					t.Fatal("workspace loaded unbounded rounds")
				}
			}
			t.Logf("%s with poisoned bank/history/unrelated pupil: %s", path, time.Since(began))
		}
		current := at["current_question"].(map[string]any)
		pagedRounds, status := v2Request(t, s1, "GET", ap+fmt.Sprintf("/questions/%.0f/rounds?limit=1&offset=3", current["id"]), nil, "")
		if status != 200 || len(pagedRounds["items"].([]any)) != 1 || pagedRounds["total"] != float64(4) {
			t.Fatal("round page loaded poisoned older round", pagedRounds)
		}
		adminServer := &Server{DB: db, Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
		for _, suffix := range []string{"", "/config", "/parts", "/readiness"} {
			data, status := v2Request(t, adminServer, "GET", base+suffix, nil, "")
			if status != 200 {
				t.Fatal("metadata read hydrated unrelated history", suffix, data)
			}
		}
		out, code = v2Request(t, s1, "POST", ap+"/ov", map[string]any{"expected_ov_revision": 1, "ov_status": "remarks", "ov_comment": "Updated synthetic note"}, "")
		if code != 200 {
			t.Fatal(out)
		}
		at = out["attempt"].(map[string]any)
	}()
	for at["status"] != "completed" {
		q := at["current_question"].(map[string]any)
		if q["status"] == "consensus" {
			out, code = v2Request(t, s1, "POST", ap+"/next-question", map[string]any{"expected_state_version": at["state_version"], "presented_question_id": q["id"]}, "")
			if code != 200 {
				t.Fatal(out)
			}
			at = out["attempt"].(map[string]any)
			q = at["current_question"].(map[string]any)
		}
		rounds := q["rounds"].([]any)
		round := rounds[len(rounds)-1].(map[string]any)
		payload := map[string]any{"presented_question_id": q["id"], "round_id": round["id"], "value": 1}
		for _, s := range []*Server{s1, s2} {
			key := UUID()
			out, code = v2Request(t, s, "POST", ap+"/vote", payload, key)
			if code != 200 {
				t.Fatal(out)
			}
			at = out["attempt"].(map[string]any)
			replay, recode := v2Request(t, s, "POST", ap+"/vote", payload, key)
			if recode != 200 || replay["outcome"] != out["outcome"] {
				t.Fatal("replay changed result")
			}
		}
	}
	if at["result"].(map[string]any)["rounded_total"] != float64(5) {
		t.Fatalf("wrong final score %v", at)
	}
	loaded, err := LoadV2Snapshot(context.Background(), db, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := loaded.Divisions[1].Attempts[0]
	if a.OVStatus == nil || *a.OVStatus != "remarks" || a.OVRevision != 2 || a.CalculatedGrade != 5 || len(a.Presented) != 2 || len(a.Presented[0].Rounds) != 4 {
		t.Fatalf("relational state mismatch: %+v", a)
	}
	// A configuration edit changes the placement; completed attempts retain their
	// original grading policy and immutable bank. No old protocol is rewritten.
	adminServer := &Server{DB: db, Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
	cfg := loaded.Divisions[1].Config
	oldConfigJSON, _ := json.Marshal(a.Config)
	newEnd := cfg.EndAt.Add(time.Hour)
	var definitionsBefore int
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_definitions_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID).Scan(&definitionsBefore); err != nil {
		t.Fatal(err)
	}
	out, code = v2Request(t, adminServer, "PUT", base+"/config", map[string]any{"expected_revision": cfg.Revision, "start_at": cfg.StartAt, "end_at": newEnd, "fractional_mode": cfg.FractionalMode, "tie_breaker_source_mode": cfg.TieBreakerSourceMode, "tie_breaker_half_mode": cfg.TieBreakerHalfMode, "thresholds": cfg.Thresholds}, "")
	if code != 200 {
		t.Fatal(out)
	}
	loaded, err = LoadV2Snapshot(context.Background(), db, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	newConfigJSON, _ := json.Marshal(loaded.Divisions[1].Attempts[0].Config)
	var definitionsAfter int
	if err = db.QueryRow("SELECT COUNT(*) FROM exam_definitions_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID).Scan(&definitionsAfter); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldConfigJSON, newConfigJSON) || definitionsAfter != definitionsBefore {
		t.Fatal("configuration edit rewrote bank or historical grading policy")
	}
	studentServer := &Server{DB: db, Deps: &performanceIdentity{actor: f.student, members: f.p.Members}}
	out, code = v2Request(t, studentServer, "GET", base+fmt.Sprintf("/results/%d", f.student.AccountID), nil, "")
	if code != 200 || out["question_count"] != float64(2) || out["rounded_total"] != float64(5) {
		t.Fatal("targeted student result changed", out)
	}
	// The archived JSON remains unchanged while relational conduct advances.
	var archived []byte
	if err = db.QueryRow("SELECT document FROM exams_catalog_v1 WHERE id=?", f.e.ID).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	legacy, err := decodeExam(archived, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacy.Divisions[1].Attempts) != 0 {
		t.Fatal("hot command rewrote legacy aggregate")
	}
}

func TestV2SQLQuestionPagination5000(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.e.Questions = nil
	for i := 0; i < 5000; i++ {
		f.e.Questions = append(f.e.Questions, Question{ID: int64(10000 + i), PartID: f.e.Parts[i%2].ID, Text: fmt.Sprintf("Synthetic numbered question %04d", i), Answer: fmt.Sprintf("Answer %04d", i), Revision: 1})
	}
	f.e.NextID = 20000
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Logf("5000-question initial snapshot: %s", time.Since(began))
	s := &Server{DB: db, Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
	base := fmt.Sprintf("/v1/exams/%d/questions", f.e.ID)
	for _, tc := range []struct {
		query            string
		total, offset, n int
	}{{"?limit=25", 5000, 0, 25}, {"?limit=25&offset=2475", 5000, 2475, 25}, {fmt.Sprintf("?part_id=%d&limit=25&offset=2490", f.e.Parts[0].ID), 2500, 2490, 10}, {"?q=question%200042&limit=25", 1, 0, 1}, {"?limit=25&offset=9000", 5000, 5000, 0}} {
		began = time.Now()
		out, code := v2Request(t, s, "GET", base+tc.query, nil, "")
		if code != 200 {
			t.Fatal(out)
		}
		if int(out["total"].(float64)) != tc.total || int(out["offset"].(float64)) != tc.offset || len(out["items"].([]any)) != tc.n {
			t.Fatalf("wrong page %s: %v", tc.query, out)
		}
		t.Logf("questions %s: %s", tc.query, time.Since(began))
	}
	// A row outside the page must never be decoded just to serve the first page.
	var old []byte
	if err = db.QueryRow("SELECT data FROM exam_questions_v2 WHERE organization_id=? AND exam_id=? AND id=14999", f.e.OrganizationID, f.e.ID).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE exam_questions_v2 SET data=? WHERE organization_id=? AND exam_id=? AND id=14999", `{"id":"poison"}`, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("UPDATE exam_questions_v2 SET data=? WHERE organization_id=? AND exam_id=? AND id=14999", old, f.e.OrganizationID, f.e.ID)
	out, code := v2Request(t, s, "GET", base+"?limit=25", nil, "")
	if code != 200 || len(out["items"].([]any)) != 25 {
		t.Fatal(out)
	}
	_, code = v2Request(t, s, "GET", base+"?limit=25&offset=4975", nil, "")
	if code != 503 {
		t.Fatal("selected corrupt question must fail closed")
	}
}

func TestV2SQLAppealPageAndFrozenSave(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.start(t)
	f.consensus(t, 1)
	f.next(t)
	f.consensus(t, 1)
	at := &f.e.Divisions[1].Attempts[0]
	for i := 0; i < 601; i++ {
		at.Appeals = append(at.Appeals, Appeal{ID: f.e.Alloc(), Grade: i % 6, PreviousGrade: 5, ActorID: f.admin.AccountID, At: f.p.Now})
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE exam_appeals_v2 SET data=? WHERE organization_id=? AND exam_id=? AND id=?", `{"id":"poison"}`, f.e.OrganizationID, f.e.ID, at.Appeals[600].ID); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db, Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
	path := fmt.Sprintf("/v1/exams/%d/attempts/%d/appeals", f.e.ID, at.ID)
	out, code := v2Request(t, s, "GET", path+"?limit=25&offset=575", nil, "")
	if code != 200 || len(out["items"].([]any)) != 25 || out["total"] != float64(601) {
		t.Fatal("appeals loaded unrelated history", out)
	}
	_, code = v2Request(t, s, "GET", path+"?limit=25&offset=600", nil, "")
	if code != 503 {
		t.Fatal("selected corrupt appeal must fail closed")
	}
	s.Deps = &performanceIdentity{actor: f.x1, members: f.p.Members}
	_, code = v2Request(t, s, "GET", path, nil, "")
	if code != 403 {
		t.Fatal("examiner may not access admin appeals")
	}
	last, _ := json.Marshal(at.Appeals[600])
	if _, err = db.Exec("UPDATE exam_appeals_v2 SET data=? WHERE organization_id=? AND exam_id=? AND id=?", last, f.e.OrganizationID, f.e.ID, at.Appeals[600].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE exam_appeals_v2 SET data=? WHERE organization_id=? AND exam_id=? AND id=?", `{"id":"poison"}`, f.e.OrganizationID, f.e.ID, at.Appeals[0].ID); err != nil {
		t.Fatal(err)
	}
	s.Deps = &performanceIdentity{actor: f.student, members: f.p.Members}
	for _, path := range []string{fmt.Sprintf("/v1/exams/%d/results/%d", f.e.ID, f.student.AccountID), fmt.Sprintf("/v1/exams/%d/attempts/%d", f.e.ID, at.ID)} {
		out, code = v2Request(t, s, "GET", path, nil, "")
		if code != 200 || out["grade"] != float64(0) || out["question_count"] != float64(2) {
			t.Fatal("student result read old private appeals", out)
		}
	}
	// Even accidental callers bypassing the HTTP gate cannot write during freeze.
	tx, err = db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = SetV2Route(context.Background(), tx, f.e.OrganizationID, f.e.ID, "FROZEN"); err != nil {
		t.Fatal(err)
	}
	if err = save(context.Background(), tx, f.e); err == nil || err.Error() != "exam_migrating" {
		t.Fatal("frozen save did not fail closed", err)
	}
}
