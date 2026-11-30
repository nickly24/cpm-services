package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Uses its own synthetic database on a dedicated disposable local Mongo only.
func TestTextAliasRecalcMongoAcrossDivisionsAndFences(t *testing.T) {
	uri := os.Getenv("CPM_TEXT_RECALC_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("set dedicated loopback text regrade QA Mongo URI")
	}
	if uri != "mongodb://127.0.0.1:27321" {
		t.Fatal("requires dedicated text regrade QA Mongo")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	db := client.Database("text_regrade_qa_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.Drop(cleanup); err != nil {
			t.Error(err)
		}
	})
	store := &Store{Collection: db.Collection(CollectionName)}
	key := strings.Repeat("q", 48)
	s := &Server{Store: store, Config: Config{ServiceKey: key}}
	mux := http.NewServeMux()
	s.internalRoutes(mux)
	call := func(path string, body any, authorized bool, want int) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		if authorized {
			r.Header.Set("X-Service-Key", key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s status=%d want=%d body=%s", path, w.Code, want, w.Body.String())
		}
		var response struct{ Data map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	tid, beforeID, afterID := bson.NewObjectID(), bson.NewObjectID(), bson.NewObjectID()
	beforeQ := []Question{{QuestionID: 1, Type: "text", Text: "Город", Points: 1, CorrectAnswers: []string{"Питер"}}}
	afterQ := []Question{{QuestionID: 1, Type: "text", Text: "Город", Points: 1, CorrectAnswers: []string{"Питер", "Москва"}}}
	// Keep two other questions in the bank but issue different subsets to different students.
	beforeQ = append(beforeQ, Question{QuestionID: 2, Type: "text", Points: 5, CorrectAnswers: []string{"да"}}, Question{QuestionID: 3, Type: "text", Points: 7, CorrectAnswers: []string{"нет"}})
	afterQ = append(afterQ, beforeQ[1:]...)
	lastID := bson.NewObjectID()
	enabled := true
	batch := &ChangeBatch{EventID: "qa-alias-event", BeforeVersionID: beforeID, AfterVersionID: afterID, ChangedAt: now, RecalculateOnChange: &enabled}
	laterBatch := &ChangeBatch{EventID: "qa-removal", BeforeVersionID: afterID, AfterVersionID: lastID, ChangedAt: now.Add(time.Millisecond), RecalculateOnChange: &enabled}
	for _, ver := range []ContentVersion{
		{ID: beforeID, TestID: tid, OrganizationID: 1, Questions: beforeQ},
		{ID: afterID, TestID: tid, OrganizationID: 1, Questions: afterQ, Batch: batch},
		{ID: lastID, TestID: tid, OrganizationID: 1, Questions: afterQ[:1], Batch: laterBatch},
	} {
		if _, err := db.Collection(ContentCollectionName).InsertOne(ctx, ver); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Collection.InsertOne(ctx, Document{ID: tid, OrganizationID: 1, OwnerDivisionID: 11, Revision: 3, Questions: afterQ[:1], ContentVersionID: lastID, HistoryVersionIDs: []bson.ObjectID{beforeID, afterID, lastID}, Placements: []Placement{{DivisionID: 11}, {DivisionID: 12}}}); err != nil {
		t.Fatal(err)
	}
	seed := func(division int64) Attempt {
		sub := bson.NewObjectID()
		accepted := now.Add(-time.Minute)
		return Attempt{ID: bson.NewObjectID(), SubmissionID: &sub, OrganizationID: 1, DivisionID: division, AccountID: 7, TestID: tid, VersionID: beforeID, Active: true, Status: "accepted", Revision: 1, AcceptedAt: &accepted, CalculationRevision: 1, CalculationStatus: "ready", QuestionOrder: []int64{1}, Answers: []SubmittedAnswer{{QuestionID: 1, Value: " Москва "}}, SnapshotHash: "frozen", Result: &GradeResult{MaxPoints: 1, Questions: []QuestionResult{{QuestionID: 1}}}}
	}
	// More than one page; the same account may have independent attempts in both divisions.
	eligible := []Attempt{}
	for i := 0; i < 53; i++ {
		a := seed(11 + int64(i%2))
		if _, err := store.Attempts().InsertOne(ctx, a); err != nil {
			t.Fatal(err)
		}
		eligible = append(eligible, a)
	}
	excluded := []Attempt{}
	for i := 0; i < 6; i++ {
		a := seed(12)
		switch i {
		case 0:
			a.TestID = bson.NewObjectID() // Independent copy, not another placement.
		case 1:
			a.OrganizationID = 2
		case 2:
			a.Practice = true
		case 3:
			a.Active = false
		case 4:
			late := now.Add(time.Second)
			a.AcceptedAt = &late // Late offline acceptance keeps its original version.
		case 5:
			a.Status = "in_progress"
		}
		if _, err := store.Attempts().InsertOne(ctx, a); err != nil {
			t.Fatal(err)
		}
		excluded = append(excluded, a)
	}
	input := PrepareRecalculationsDTO{ChangedQuestionIDs: []int64{1}, MessageID: batch.EventID, OrganizationID: 1, TestID: tid, BeforeVersionID: beforeID, AfterVersionID: afterID, NeedsRecalc: true, Reasons: []string{"text_correct_added"}}
	call("/internal/tests/recalculations/prepare", input, false, 401)
	// Respect the setting captured by this edit, even when the policy asks for regrade.
	disabled := false
	if _, err := db.Collection(ContentCollectionName).UpdateByID(ctx, afterID, bson.M{"$set": bson.M{"change_batch.recalculate_on_test_change": disabled}}); err != nil {
		t.Fatal(err)
	}
	out := call("/internal/tests/recalculations/prepare", input, true, 200)
	if out["reason"] != "organization_recalculation_disabled" || out["processed_count"] != float64(0) {
		t.Fatal("disabled organization wasn't skipped", out)
	}
	if _, err := db.Collection(ContentCollectionName).UpdateByID(ctx, afterID, bson.M{"$set": bson.M{"change_batch.recalculate_on_test_change": true}}); err != nil {
		t.Fatal(err)
	}
	store.cache().invalidate(1, tid)
	// Immutable content cache is normally safe; this fixture alone changed a version.
	store.payloadCache = newDataCache()
	// Deliver the later deletion before the earlier alias change. It affects a student
	// who received 2 and 1; the remaining 53 students received only question 1.
	overlap := seed(12)
	overlap.QuestionOrder = []int64{2, 1}
	overlap.Result = &GradeResult{MaxPoints: 6, Questions: []QuestionResult{{QuestionID: 2}, {QuestionID: 1}}}
	if _, err := store.Attempts().InsertOne(ctx, overlap); err != nil {
		t.Fatal(err)
	}
	later := PrepareRecalculationsDTO{MessageID: laterBatch.EventID, OrganizationID: 1, TestID: tid, BeforeVersionID: afterID, AfterVersionID: lastID, NeedsRecalc: true, ChangedQuestionIDs: []int64{2, 3}}
	if out := call("/internal/tests/recalculations/prepare", later, true, 200); out["processed_count"] != float64(1) {
		t.Fatalf("unrelated attempts should keep their previous revisions: %v", out)
	}
	updated, err := store.attempt(ctx, overlap.OrganizationID, overlap.ID)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.currentJob(ctx, updated)
	if err != nil || !reflect.DeepEqual(job.QuestionOrder, []int64{1}) || !reflect.DeepEqual(job.ExcludedQuestionIDs, []int64{2}) || !reflect.DeepEqual(updated.QuestionOrder, []int64{2, 1}) || !reflect.DeepEqual(job.Questions[0].CorrectAnswers, afterQ[0].CorrectAnswers) {
		t.Fatalf("updated grade must cover the accumulated edits to issued questions only: %+v, %v", job, err)
	}
	processed, pages := 0, 0
	for {
		out = call("/internal/tests/recalculations/prepare", input, true, 200)
		processed += int(out["processed_count"].(float64))
		pages++
		input.Cursor, _ = out["next_cursor"].(string)
		if input.Cursor == "" {
			break
		}
	}
	if processed != 53 || pages != 2 {
		t.Fatalf("lost cross-division page: %d attempts/%d pages", processed, pages)
	}
	input.Cursor = ""
	for {
		out = call("/internal/tests/recalculations/prepare", input, true, 200)
		if out["processed_count"] != float64(0) {
			t.Fatal("replayed content edit duplicated jobs", out)
		}
		input.Cursor, _ = out["next_cursor"].(string)
		if input.Cursor == "" {
			break
		}
	}
	divisions := map[int64]int{}
	for _, old := range eligible {
		a, err := store.attempt(ctx, old.OrganizationID, old.ID)
		if err != nil {
			t.Fatal(err)
		}
		if a.CalculationRevision != 2 || a.CalculationStatus != "queued" || a.Result != nil || a.DivisionID != old.DivisionID || a.SubmissionID == nil || *a.SubmissionID != *old.SubmissionID || a.VersionID != beforeID || a.GradingVersionID != afterID || !reflect.DeepEqual(a.Answers, old.Answers) || a.SnapshotHash != old.SnapshotHash {
			t.Fatal("regrade changed accepted identity/input or lost version/scope")
		}
		job, err := store.currentJob(ctx, a)
		if err != nil || job.DivisionID != old.DivisionID || !reflect.DeepEqual(job.Questions[0].CorrectAnswers, []string{"Питер", "Москва"}) {
			t.Fatal("new job lost accepted answer or division", err)
		}
		result := ResultDTO{CalculationRevision: job.Revision, InputHash: job.InputHash, GradingVersionID: job.GradingVersionID, ExcludedQuestionIDs: job.ExcludedQuestionIDs, GradeResult: GradeResult{Score: 100, EarnedPoints: 1, MaxPoints: 1, Questions: []QuestionResult{{QuestionID: 1, Points: 1, IsCorrect: true}}}}
		path := fmt.Sprintf("/internal/tests/submissions/%s/result", old.SubmissionID.Hex())
		call(path, result, true, 200)
		call(path, result, true, 200)
		a, err = store.attempt(ctx, old.OrganizationID, old.ID)
		if err != nil || a.Result.Score != 100 || len(a.CalculationHistory) != 2 {
			t.Fatal("new result/history wasn't persisted exactly once", err)
		}
		divisions[a.DivisionID]++
	}
	updated, err = store.attempt(ctx, overlap.OrganizationID, overlap.ID)
	if err != nil || updated.CalculationRevision != 2 || updated.GradingVersionID != lastID {
		t.Fatalf("older alias edit overwrote later effective job: %+v %v", updated, err)
	}
	// Pre-feature Calculate sends no change list. Legacy requests must still work.
	legacy := seed(11)
	if _, err := store.Attempts().InsertOne(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	input.ChangedQuestionIDs = nil
	legacyCount := 0
	for {
		out = call("/internal/tests/recalculations/prepare", input, true, 200)
		legacyCount += int(out["processed_count"].(float64))
		input.Cursor, _ = out["next_cursor"].(string)
		if input.Cursor == "" {
			break
		}
	}
	if legacyCount != 1 {
		t.Fatalf("legacy worker regraded %d new submissions, expected 1", legacyCount)
	}
	if len(divisions) != 2 {
		t.Fatal("only one division was regraded", divisions)
	}
	for _, old := range excluded {
		a, err := store.attempt(ctx, old.OrganizationID, old.ID)
		if err != nil || !reflect.DeepEqual(a, old) {
			t.Fatal("independent copy, foreign org, practice, reset, late or in-progress attempt changed", err)
		}
	}
}
