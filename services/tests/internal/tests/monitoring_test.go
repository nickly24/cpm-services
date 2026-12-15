package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestMonitoringRequiresScopedResultsAccessAndValidInputs(t *testing.T) {
	s := &Server{}
	admin := Actor{Role: "admin", OrganizationAdmin: true, OrganizationID: 7}
	test := "&test_id=" + bson.NewObjectID().Hex()
	for _, fn := range []handler{s.attemptList, s.submissionList} {
		for _, role := range []string{"student", "staff_admin"} {
			viewer := Actor{Role: role, AccountID: 13, OrganizationID: 7, Permissions: map[string]Permission{"tests": {View: true}, "users": {View: true}}}
			_, _, err := fn(httptest.NewRequest("GET", "/?view=compact"+test, nil), viewer, 11)
			if err != denied {
				t.Fatalf("compact monitoring granted to %s: %v", role, err)
			}
		}
		for _, q := range []string{"", test + "&limit=101", test + "&offset=-1", test + "&search=%00", test + "&search=" + strings.Repeat("я", 501)} {
			_, _, err := fn(httptest.NewRequest("GET", "/?view=compact"+q, nil), admin, 11)
			if err == nil {
				t.Fatal("invalid monitoring filter allowed", q)
			}
		}
	}
	if _, _, err := s.attemptList(httptest.NewRequest("GET", "/?view=compact"+test+"&status=bad", nil), admin, 11); err == nil {
		t.Fatal("invalid attempt status accepted")
	}
}

func TestMonitoringProjectsOnlyCountersAndPaginatesInMongo(t *testing.T) {
	id := bson.NewObjectID()
	viewer := Actor{Role: "staff_admin", OrganizationID: 7, Permissions: map[string]Permission{"test-results": {View: true}}}
	page := ratingMongoBatch(AttemptsCollection, bson.M{"totals": bson.A{bson.M{"total": 425}}, "items": bson.A{bson.M{"_id": bson.NewObjectID(), "test_id": id, "account_id": int64(53), "answered_count": 2, "total_questions": 12, "calculation_status": "failed", "score": 100}}})
	store, commands := cacheMongoStore(t, page, page, ratingMongoBatch(AttemptsCollection))
	s := &Server{Store: store}
	for i, fn := range []handler{s.attemptList, s.submissionList, s.submissionStats} {
		r := httptest.NewRequest("GET", "/?view=compact&test_id="+id.Hex()+"&limit=10&offset=40", nil)
		data, code, err := fn(r, viewer, 11)
		if err != nil || code != 200 || len(*commands) != i+1 || (*commands)[i].name != "aggregate" {
			t.Fatal("expected one aggregate per request", code, err, len(*commands))
		}
		cmd := (*commands)[i].raw
		stages, _ := cmd.Lookup("pipeline").Array().Values()
		match := stages[0].Document().Lookup("$match").Document()
		if match.Lookup("organization_id").Int64() != 7 || match.Lookup("division_id").Int64() != 11 || !match.Lookup("active").Boolean() || match.Lookup("practice").Boolean() || match.Lookup("test_id").ObjectID() != id {
			t.Fatal("scope lost", match)
		}
		project := stages[1].Document().Lookup("$project").Document()
		for _, key := range []string{"answers", "question_order", "issued_multitest", "commits", "result", "questions", "outbox"} {
			if project.Lookup(key).Type != 0 {
				t.Fatal("projected private attempt contents", key)
			}
		}
		if i == 2 {
			if stages[2].Document().Lookup("$group").Type == 0 || data.(submissionSummary) != (submissionSummary{DivisionID: 11}) {
				t.Fatal("empty summary should have zero totals and null average", data)
			}
			continue
		}
		if project.Lookup("answered_count", "$size").Type == 0 || project.Lookup("total_questions", "$size").Type == 0 {
			t.Fatal("array sizes must be projected in Mongo", project)
		}
		items, _ := stages[2].Document().Lookup("$facet", "items").Array().Values()
		sort := items[0].Document().Lookup("$sort").Document()
		if sort.Lookup("started_at").AsInt64() != -1 || sort.Lookup("_id").AsInt64() != -1 || items[1].Document().Lookup("$skip").AsInt64() != 40 || items[2].Document().Lookup("$limit").AsInt64() != 10 {
			t.Fatal("incorrect page", items)
		}
		body := data.(map[string]any)
		item := body["items"].([]map[string]any)[0]
		if body["total"] != int64(425) || item["full_name"] != "Аккаунт 53" || item["result"] != nil || item["answered_count"] != 2 {
			t.Fatal("wrong total, name, score or progress", body)
		}
	}
}

// Opt in only on the disposable loopback Mongo, with a fresh database per run.
func TestMonitoringMongoIntegration(t *testing.T) {
	uri := os.Getenv("CPM_MONITORING_MONGO_URI")
	if uri == "" {
		t.Skip("set CPM_MONITORING_MONGO_URI for local monitoring checks")
	}
	if uri != "mongodb://127.0.0.1:27336" {
		t.Fatal("requires dedicated loopback QA Mongo")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	db := client.Database("monitoring_qa_" + bson.NewObjectID().Hex())
	defer func() {
		if err := db.Drop(context.Background()); err != nil {
			t.Error("cleanup", err)
		}
	}()
	store := &Store{Collection: db.Collection(CollectionName)}
	id := bson.NewObjectID()
	now := time.Now().UTC().Truncate(time.Millisecond)
	rows := []Attempt{}
	people := []map[string]any{}
	for i := 1; i <= 425; i++ {
		a := Attempt{
			ID: bson.NewObjectID(), AccountID: int64(i), TestID: id, OrganizationID: 7, DivisionID: 11,
			Active: true, Status: "in_progress", Revision: 13, StartedAt: now.Add(time.Duration(i-500) * time.Second), AnswerDeadline: now.Add(time.Hour),
			QuestionOrder: []int64{1, 2}, Answers: []SubmittedAnswer{{QuestionID: 1, Value: "SECRET_ANSWER"}}, Commits: []Commit{{ID: "SECRET_COMMIT"}},
			Multi: &IssuedMulti{Questions: []Question{{QuestionID: 1, Text: strings.Repeat("SECRET_QUESTION", 1000)}, {QuestionID: 2}}},
		}
		if i <= 320 {
			sub := bson.NewObjectID()
			a.Status, a.AcceptedAt, a.SubmissionID, a.CalculationRevision = "accepted", &now, &sub, 3
			switch {
			case i <= 300:
				a.CalculationStatus = "ready"
				a.Result = &GradeResult{Score: 91 * (i % 2), Questions: []QuestionResult{{QuestionID: 1, IsCorrect: true}}}
			case i <= 305:
				a.CalculationStatus = "failed"
				a.Result = &GradeResult{Score: 100} // stale result must not affect the sort
			default:
				a.CalculationStatus = []string{"queued", "processing", "retrying"}[i%3]
			}
		} else if i > 370 {
			a.AnswerDeadline = now.Add(-time.Minute)
		}
		if i == 425 {
			a.Answers = nil
		} else {
			people = append(people, map[string]any{"account_id": i, "profile_id": i + 1000, "full_name": fmt.Sprintf("Ученик %03d", i), "is_active": i%2 == 0})
		}
		rows = append(rows, a)
	}
	for i := 0; i < 5; i++ {
		extra := rows[0]
		extra.ID = bson.NewObjectID()
		sub := bson.NewObjectID()
		extra.SubmissionID = &sub
		switch i {
		case 0:
			extra.OrganizationID++
		case 1:
			extra.DivisionID++
		case 2:
			extra.TestID = bson.NewObjectID()
		case 3:
			extra.Active = false
		case 4:
			extra.Practice = true
		}
		rows = append(rows, extra)
	}
	if _, err := store.Attempts().InsertMany(ctx, rows); err != nil {
		t.Fatal(err)
	}
	var lookups atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Org      int64   `json:"organization_id"`
			Div      []int64 `json:"division_ids"`
			Students bool    `json:"include_students"`
		}
		if r.URL.Path != "/internal/core/test-references" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Org != 7 || len(q.Div) != 1 || q.Div[0] != 11 || !q.Students {
			t.Error("wrong directory scope", q)
		}
		lookups.Add(1)
		reply(w, 200, Envelope{true, map[string]any{"organization": Reference{ID: 7}, "divisions": []Reference{{ID: 11, Active: true}}, "accounts_complete": true, "account_projection_version": 1, "accounts": people}})
	}))
	defer core.Close()
	s := &Server{Store: store, Dependencies: NewDependencies(Config{CoreURL: core.URL})}
	admin := Actor{Role: "admin", OrganizationAdmin: true, OrganizationID: 7}
	read := func(fn handler, actor Actor, q string) any {
		t.Helper()
		r := httptest.NewRequest("GET", "/?test_id="+id.Hex()+q, nil).WithContext(ctx)
		data, code, err := fn(r, actor, 11)
		if err != nil || code != 200 {
			t.Fatal(q, code, err)
		}
		return data
	}
	stats := read(s.submissionStats, admin, "").(submissionSummary)
	raw, _ := json.Marshal(stats)
	t.Logf("425 official attempts, summary %d bytes: %s", len(raw), raw)
	if stats.Ready != 300 || stats.Failed != 5 || stats.Queued != 15 || stats.Accepted != 320 || stats.AttemptsActive != 105 || stats.AttemptsInProgress != 50 || stats.AttemptsExpired != 55 || stats.AverageScore == nil || *stats.AverageScore != 45.5 || len(raw) > 1024 {
		t.Fatal("incorrect summary", stats)
	}
	if filtered := read(s.submissionStats, admin, "&calculation_status=queued").(submissionSummary); filtered.Accepted != 5 || filtered.Queued != 5 || filtered.AverageScore != nil || filtered.AttemptsActive != 0 {
		t.Fatal("incorrect queue filter", filtered)
	}
	student := Actor{Role: "student", OrganizationID: 7, AccountID: 425}
	if own := read(s.submissionStats, student, "&account_id=1").(submissionSummary); own.AttemptsExpired != 1 || own.AttemptsActive != 1 || own.Accepted != 0 {
		t.Fatal("student account filter escaped scope", own)
	}
	if lookups.Load() != 0 {
		t.Fatal("summary requested users")
	}
	page := func(fn handler, actor Actor, q string, total int64, n int) []map[string]any {
		t.Helper()
		before := lookups.Load()
		out := read(fn, actor, "&view=compact&limit=10"+q).(map[string]any)
		items := out["items"].([]map[string]any)
		if len(items) != n || out["total"] != total {
			t.Fatalf("query %s: got %d/%v want %d/%d", q, len(items), out["total"], n, total)
		}
		if actor.OrganizationAdmin {
			before++
		}
		if lookups.Load() != before {
			t.Fatal("unexpected Core calls for page")
		}
		raw, _ := json.Marshal(out)
		for _, key := range []string{"SECRET_", `"answers"`, `"questions"`, `"commits"`, `"question_order"`, `"question_results"`, `"issued_multitest"`} {
			if strings.Contains(string(raw), key) {
				t.Fatal("sensitive field leaked", key)
			}
		}
		if len(raw) > 8192 {
			t.Fatal("unexpectedly large page", len(raw))
		}
		t.Logf("%s: %d/%d items, %d bytes", q, n, total, len(raw))
		return items
	}
	top := page(s.attemptList, admin, "&status=active", 105, 10)[0]
	if top["account_id"] != int64(425) || top["full_name"] != "Аккаунт 425" || top["answered_count"] != 0 || top["total_questions"] != 2 || top["status"] != "expired_pending_upload" {
		t.Fatal(top)
	}
	last := page(s.attemptList, admin, "&status=active&offset=100", 105, 5)
	if last[4]["account_id"] != int64(321) || last[4]["status"] != "in_progress" {
		t.Fatal(last)
	}
	page(s.attemptList, admin, "&status=in_progress", 50, 10)
	page(s.attemptList, admin, "&status=expired_pending_upload", 55, 10)
	search := "&search=" + url.QueryEscape("УчЕНик 42")
	page(s.attemptList, admin, "&status=active"+search, 5, 5)
	page(s.attemptList, admin, "&account_id=1"+search, 0, 0)
	page(s.attemptList, admin, "&search="+url.QueryEscape("Аккаунт 425"), 1, 1)
	viewer := Actor{Role: "staff_admin", OrganizationID: 7, Permissions: map[string]Permission{"test-results": {View: true}}}
	page(s.attemptList, viewer, search, 0, 0)
	page(s.attemptList, viewer, "&search="+url.QueryEscape("Аккаунт 42"), 7, 7)
	// Equal scores retain the previous order, including across page boundaries.
	for offset, ids := range map[int][]int64{
		0: {299, 297}, 149: {1, 300}, 299: {2, 320},
	} {
		items := page(s.submissionList, admin, fmt.Sprintf("&offset=%d", offset), 320, 10)
		for i, id := range ids {
			if items[i]["account_id"] != id {
				t.Fatalf("index %d: got %v, want account %d", offset+i, items[i], id)
			}
		}
	}
	sub := page(s.submissionList, admin, "&calculation_status=ready&offset=295", 300, 5)[0]
	if sub["account_id"] != int64(10) || sub["full_name"] != "Ученик 010" || sub["result"].(map[string]int)["score"] != 0 || sub["answered_count"] != 1 || sub["revision"] != int64(13) || sub["calculation_revision"] != int64(3) {
		t.Fatal(sub)
	}
	page(s.submissionList, admin, "&calculation_status=ready&search="+url.QueryEscape("ученик 29")+"&offset=7", 10, 3)
	if item := page(s.submissionList, admin, "&calculation_status=failed", 5, 5)[0]; item["result"] != nil {
		t.Fatal("failure exposes a score", item)
	}
	legacy := read(s.attemptList, admin, "&limit=1").(map[string]any)
	if legacy["total"] != int64(425) || len(legacy["items"].([]any)[0].(AttemptView).Questions) != 2 {
		t.Fatal("legacy attempts changed")
	}
	if out := read(s.submissionList, admin, "&limit=1").(map[string]any); out["total"] != stats.Accepted || out["items"].([]any)[0].(SubmissionView).IssuedQuestionCount != 2 {
		t.Fatal("legacy submissions changed")
	}
}
