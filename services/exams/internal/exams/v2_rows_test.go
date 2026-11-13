package exams

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestV2BankIdentityExcludesPlacementAndAttemptConfig(t *testing.T) {
	f := fixtureDomain(t, "round_down")
	e := f.e
	e.Questions = nil
	for i := 0; i < 5000; i++ {
		e.Questions = append(e.Questions, Question{ID: int64(10000 + i), PartID: e.Parts[0].ID, Text: "Question", Answer: "Answer", Revision: 1})
	}
	for i := 0; i < 500; i++ {
		cfg := e.Divisions[1].Config
		cfg.Revision = int64(i + 1)
		start := time.Date(2026, 11, 13, 12, 0, i, 0, time.UTC)
		cfg.StartAt = &start
		e.Divisions[1].Attempts = append(e.Divisions[1].Attempts, Attempt{ID: int64(20000 + i), Student: Member{AccountID: int64(30000 + i)}, Config: cfg, Parts: e.Parts, Questions: e.Questions})
	}
	began := time.Now()
	rows, err := v2BuildRows(e)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("500 attempts sharing 5000 questions normalized in %s", time.Since(began))
	if len(rows["exam_definitions_v2"]) != 1 || len(rows["exam_definition_questions_v2"]) != 5000 {
		t.Fatal("bank duplicated by config or attempt")
	}
	for _, node := range rows["exam_attempts_v2"] {
		var a Attempt
		if err = json.Unmarshal(node.Data, &a); err != nil {
			t.Fatal(err)
		}
		if a.Config.Revision == 0 || len(a.Config.Thresholds) == 0 {
			t.Fatal("attempt config snapshot missing")
		}
	}
	// Editing placement dates must not create or rewrite a 5000-question version.
	cfg := e.Divisions[1].Config
	cfg.Revision++
	start := time.Now().UTC()
	cfg.StartAt = &start
	e.Divisions[1].Config = cfg
	after, err := v2BuildRows(e)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"exam_definitions_v2", "exam_definition_parts_v2", "exam_definition_questions_v2"} {
		if !reflect.DeepEqual(rows[table], after[table]) {
			t.Fatalf("placement config rewrote %s", table)
		}
	}
	// An actual new bank revision remains distinct from the old frozen attempt bank.
	e.Questions = append([]Question(nil), e.Questions...)
	e.Questions[0].Text = "Changed"
	changed, err := v2BuildRows(e)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed["exam_definitions_v2"]) != 2 {
		t.Fatal("bank revisions collapsed")
	}
}
func TestV2DuplicateKeysRejectConflictingRows(t *testing.T) {
	rows := v2Rows{}
	if err := rows.put("exam_questions_v2", []any{1, 2, 3}, []any{4, 0}, Question{ID: 3}); err != nil {
		t.Fatal(err)
	}
	if err := rows.put("exam_questions_v2", []any{1, 2, 3}, []any{4, 0}, Question{ID: 3}); err != nil {
		t.Fatal("identical shared row must be accepted", err)
	}
	if err := rows.put("exam_questions_v2", []any{1, 2, 3}, []any{4, 1}, Question{ID: 3}); err == nil {
		t.Fatal("conflicting duplicate silently overwritten")
	}
	f := fixtureDomain(t, "round_down")
	f.e.Questions = append(f.e.Questions, f.e.Questions[0])
	if _, err := v2BuildRows(f.e); err == nil {
		t.Fatal("duplicate question silently lost")
	}
}

func TestV2TimestampIndexPrecisionKeepsJSONNanoseconds(t *testing.T) {
	at := time.Date(2026, 11, 13, 12, 0, 0, 123456789, time.FixedZone("offset", 3*3600))
	typed, ok := v2MaybeTime(&at).(time.Time)
	if !ok || typed.Location() != time.UTC || typed.Nanosecond() != 123456000 {
		t.Fatal("SQL timestamp precision depends on database rounding")
	}
	raw, err := json.Marshal(v2Vote{Value: 1, At: &at})
	if err != nil {
		t.Fatal(err)
	}
	var restored v2Vote
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.At == nil || !restored.At.Equal(at) || restored.At.Nanosecond() != 123456789 {
		t.Fatal("public vote timestamp lost nanoseconds")
	}
}
