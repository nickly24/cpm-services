package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The default survives replacing an entire catalog document after the backfill.
func TestPlacementQuestionLimitBSONCompatibility(t *testing.T) {
	for _, doc := range []bson.M{{}, {"question_limit": nil}, {"question_limit": 20}} {
		raw, err := bson.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		var settings Settings
		if err := bson.Unmarshal(raw, &settings); err != nil {
			t.Fatal(err)
		}
		encoded, err := bson.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		limit, err := bson.Raw(encoded).LookupErr("question_limit")
		if err != nil {
			t.Fatal(err)
		}
		if doc["question_limit"] == nil {
			if limit.Type != bson.TypeNull {
				t.Fatalf("default must persist as BSON null: %v", limit)
			}
		} else if n, ok := limit.AsInt64OK(); !ok || n != 20 {
			t.Fatalf("numeric limit lost: %v", limit)
		}
	}
}

func TestPlacementDrawUsesDistinctIDsAndSupportsLegacySettings(t *testing.T) {
	bank := make([]Question, 100)
	for i := range bank {
		bank[i] = Question{QuestionID: int64(2*i + 1)}
	}
	for _, tc := range []struct {
		settings string
		want     int
	}{
		{`{}`, 100}, {`{"question_limit":null}`, 100},
		{`{"question_limit":1}`, 1}, {`{"question_limit":20}`, 20}, {`{"question_limit":100}`, 100},
		{`{"question_limit":0}`, -1}, {`{"question_limit":-2}`, -1}, {`{"question_limit":101}`, -1},
	} {
		t.Run(tc.settings, func(t *testing.T) {
			var settings Settings
			if err := json.Unmarshal([]byte(tc.settings), &settings); err != nil {
				t.Fatal(err)
			}
			ids, err := drawQuestionOrder(bank, settings.QuestionLimit)
			if tc.want < 0 {
				if err == nil {
					t.Fatal("accepted impossible question limit")
				}
				return
			}
			if err != nil || len(ids) != tc.want {
				t.Fatalf("draw length %d, error %v", len(ids), err)
			}
			seen := map[int64]bool{}
			for _, id := range ids {
				if id < 1 || id > 199 || id%2 == 0 || seen[id] {
					t.Fatal("unexpected or duplicate ID", id)
				}
				seen[id] = true
			}
		})
	}
}

func TestPlacementLimitGuardsEditsAcrossAllDivisions(t *testing.T) {
	limit := 2
	doc := cacheDocument()
	doc.Questions = append(doc.Questions, Question{QuestionID: 2})
	doc.Placements = append(doc.Placements, Placement{DivisionID: 12, Settings: Settings{QuestionLimit: &limit}})
	next := doc
	next.Questions = next.Questions[:1]
	_, err := (&Server{}).saveContent(context.Background(), doc, next, 1, Actor{})
	if err == nil || err.Error() != "question_limit_exceeds_bank" {
		t.Fatalf("missing second placement limit check: %v", err)
	}
}

func TestIssuedQuestionsDriveResumeAnswerValidationAndSubmissionSize(t *testing.T) {
	doc := cacheDocument()
	doc.Questions = append(doc.Questions, Question{QuestionID: 3, Type: "text", CorrectAnswers: []string{"alias"}}, Question{QuestionID: 8, Type: "text"})
	version := ContentVersion{ID: doc.ContentVersionID, TestID: doc.ID, OrganizationID: doc.OrganizationID, Questions: doc.Questions}
	store, _ := cacheMongoStore(t, ratingMongoBatch(ContentCollectionName, version))
	s := Server{Store: store}
	a := Attempt{ID: bson.NewObjectID(), VersionID: version.ID, OrganizationID: doc.OrganizationID, QuestionOrder: []int64{8, 1}}
	r := httptest.NewRequest("GET", "/", nil)
	for i := 0; i < 2; i++ {
		view, err := s.attemptView(r, a)
		if err != nil || len(view.Questions) != 2 || view.Questions[0].QuestionID != 8 || view.Questions[1].QuestionID != 1 {
			t.Fatalf("resume lost order: %+v, %v", view.Questions, err)
		}
	}
	questions, err := store.issuedQuestions(r, a)
	if err != nil || len(questions) != 2 || questions[0].QuestionID != 8 || questions[1].QuestionID != 1 {
		t.Fatalf("incorrect grading bank: %+v, %v", questions, err)
	}
	if _, err = normalizedAnswers(questions, []SubmittedAnswer{{3, "alias"}}); err == nil || err.Error() != "unknown_question" {
		t.Fatalf("accepted unissued answer: %v", err)
	}
	if _, err = normalizedAnswers(questions, []SubmittedAnswer{{8, "text"}}); err != nil {
		t.Fatal(err)
	}
	if submissionView(a).IssuedQuestionCount != 2 {
		t.Error("submission count did not use pinned questions")
	}

	for _, wrong := range [][]int64{{1, 1}, {8, 4}} {
		a.QuestionOrder = wrong
		if _, err = store.issuedQuestions(r, a); err == nil {
			t.Fatal("wrong question order accepted", wrong)
		}
	}
}

func TestCatalogSizeUsesPlacementBeforeStartAndIssuedListAfterStart(t *testing.T) {
	limit := 20
	row := studentCatalogRow{QuestionCount: 100, Settings: Settings{QuestionLimit: &limit}}
	now := time.Now()
	ref := Reference{Active: true}
	if got := buildStudentCatalogItem(row, ref, now).QuestionCount; got != 20 {
		t.Fatal(got)
	}
	limit = 40
	row.Attempt = &StudentAttemptSummary{TotalQuestions: 20}
	if got := buildStudentCatalogItem(row, ref, now).QuestionCount; got != 20 {
		t.Fatal(got)
	}
	row.Attempt = nil
	row.Settings.QuestionLimit = nil
	if got := buildStudentCatalogItem(row, ref, now).QuestionCount; got != 100 {
		t.Fatal(got)
	}
	row.External = true
	raw, _ := json.Marshal(buildStudentCatalogItem(row, ref, now))
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, found := fields["question_count"]; found {
		t.Fatal("external test acquired an issued question count")
	}
}

func TestPlacementFinalizeRejectsUnissuedAnswersBeforeQueuing(t *testing.T) {
	doc := cacheDocument()
	doc.Questions = append(doc.Questions, Question{QuestionID: 2, Type: "text"})
	version := ContentVersion{ID: doc.ContentVersionID, OrganizationID: doc.OrganizationID, TestID: doc.ID, Questions: doc.Questions}
	store, commands := cacheMongoStore(t, ratingMongoBatch(ContentCollectionName, version))
	s := Server{Store: store}
	now := time.Now().UTC().Truncate(time.Millisecond)
	a := Attempt{VersionID: version.ID, OrganizationID: doc.OrganizationID, QuestionOrder: []int64{1}, StartedAt: now.Add(-time.Minute), AnswerDeadline: now.Add(time.Minute), UploadDeadline: now.Add(time.Hour), Status: "in_progress"}
	input := FinalizeDTO{VersionID: version.ID, CompletedAt: now, Reason: "manual", Answers: []SubmittedAnswer{{2, "wrong scope"}}}
	_, _, err := s.acceptSnapshot(httptest.NewRequest("POST", "/", nil), a, input)
	if err == nil || err.Error() != "unknown_question" {
		t.Fatal(err)
	}
	if len(*commands) != 1 || (*commands)[0].name != "find" {
		t.Fatalf("wrote an invalid submission: %+v", commands)
	}
}

func TestPracticeFinishSendsAndChecksOnlyIssuedWeights(t *testing.T) {
	doc := cacheDocument()
	past := time.Now().Add(-time.Hour)
	doc.Placements[0].Settings.AnswersVisible = true
	doc.Placements[0].Settings.EndAt = &past
	doc.Questions = append(doc.Questions, Question{QuestionID: 2, Type: "text", Points: 50})
	version := ContentVersion{ID: doc.ContentVersionID, TestID: doc.ID, OrganizationID: doc.OrganizationID, Questions: doc.Questions}
	store, _ := cacheMongoStore(t, ratingMongoBatch(CollectionName, doc), ratingMongoBatch(CollectionName, doc),
		ratingMongoBatch(AttemptsCollection), ratingMongoBatch(ContentCollectionName, version),
		bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}, {Key: "nModified", Value: 1}})
	deps := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/core/test-references":
			_ = json.NewEncoder(w).Encode(Envelope{true, References{Organization: Reference{ID: doc.OrganizationID}, Divisions: []Reference{{ID: 11, Active: true}}, Direction: &Reference{ID: doc.DirectionID, Active: true}}})
		case "/internal/calculate/practice/finish":
			var input struct {
				Questions []Question
				Answers   []SubmittedAnswer
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Questions) != 1 || input.Questions[0].QuestionID != 1 || len(input.Answers) != 1 {
				t.Errorf("unexpected practice payload: %+v, %v", input, err)
			}
			_ = json.NewEncoder(w).Encode(Envelope{true, GradeResult{Score: 100, EarnedPoints: 2, MaxPoints: 2, Questions: []QuestionResult{{QuestionID: 1, Points: 2, IsCorrect: true}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer deps.Close()
	config := Config{CoreURL: deps.URL, CalculateURL: deps.URL}
	s := Server{Store: store, Config: config, Dependencies: NewDependencies(config)}
	a := Attempt{ID: bson.NewObjectID(), VersionID: version.ID, TestID: doc.ID, AccountID: 7, OrganizationID: doc.OrganizationID, DivisionID: 11, Practice: true, Active: true, Status: "in_progress", QuestionOrder: []int64{1}, Answers: []SubmittedAnswer{{1, "a"}}}
	body, status, err := s.finishPractice(httptest.NewRequest("POST", "/", nil), a)
	if err != nil || status != 200 {
		t.Fatalf("practice rejected subset score: %d %v", status, err)
	}
	v := body.(AttemptView)
	if v.Status != "practice_completed" || v.SubmissionID != nil || v.Result.MaxPoints != 2 || v.Result.Score != 100 || len(v.Questions) != 1 {
		t.Fatalf("unexpected practice result: %+v", v)
	}
}
