package calculate

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRecalculationIdentifiesAllChangedQuestions(t *testing.T) {
	before := []Question{
		{ID: 6, Type: "text", Points: 1, CorrectAnswers: []string{"yes"}},
		{ID: 3, Type: "text", Points: 2, CorrectAnswers: []string{"yes"}},
		{ID: 1, Type: "single", Points: 2, Answers: []Option{{ID: "a", IsCorrect: true}, {ID: "b"}}},
		{ID: 2, Type: "text", Points: 2, CorrectAnswers: []string{"yes"}},
		{ID: 4, Type: "text", Points: 2, CorrectAnswers: []string{"yes"}},
		{ID: 8, Type: "text", Points: 2, CorrectAnswers: []string{"yes"}},
	}
	after := cloneQuestions(before[:4])
	after[0].Text = "minor wording change"
	after[1].Points++
	after[1].CorrectAnswers = append(after[1].CorrectAnswers, "also yes")
	after[2].Answers[0].IsCorrect, after[2].Answers[1].IsCorrect = false, true
	after[3].Points++
	after = append(after, Question{ID: 9, Type: "text", Points: 2, CorrectAnswers: []string{"new"}})
	decision := DecideRecalc(before, after)
	if !decision.NeedsRecalc || !reflect.DeepEqual(decision.ChangedQuestionIDs, []int64{3, 1, 2, 4, 8}) {
		t.Fatalf("wrong affected questions for weighted, key, removal and cosmetic edits: %+v", decision)
	}
}

func TestSubsetGradeAndRatingUseOnlyIssuedQuestionWeights(t *testing.T) {
	// The student received two questions with different weights and only
	// answered the second. An unanswered issued question stays in the maximum.
	input := CalculationInput{
		Operation: "initial_grade", QuestionOrder: []int64{45, 17},
		Questions: []Question{
			{ID: 17, Type: "text", Points: 3, CorrectAnswers: []string{"yes"}},
			{ID: 45, Type: "text", Points: 1, CorrectAnswers: []string{"yes"}},
		},
		Answers: []PracticeAnswer{{QuestionID: 17, Value: json.RawMessage(`"yes"`)}},
	}
	check := func(earned, max, percent int, contribution float64) {
		t.Helper()
		grade, err := GradeOfficial(input)
		if err != nil || grade.MaxPoints != int64(max) || grade.EarnedPoints != int64(earned) || grade.Score != percent || len(grade.Questions) != len(input.Questions) {
			t.Fatalf("wrong issued score %+v: %v", grade, err)
		}
		rating := ratingTestInput()
		rating.Tests = []RatingTestInput{{TestID: "sample", Direction: "Subject", Source: "internal", CalculationStatus: "ready", Score: ratingFloat(float64(grade.Score))}}
		result, err := CalculateRating(rating)
		if err != nil || result.Tests.Rating != float64(percent) || *result.FinalRating != contribution {
			t.Fatalf("wrong rating for completed subset %+v: %v", result, err)
		}
	}
	check(3, 4, 75, 33.75)
	input.Operation = "regrade"
	input.Questions[0].Points = 1
	check(1, 2, 50, 22.5)
	input.Questions = input.Questions[:1]
	input.QuestionOrder = []int64{17}
	input.ExcludedQuestionIDs = []int64{45}
	check(1, 1, 100, 45)
	input.Questions = nil
	input.QuestionOrder = nil
	input.ExcludedQuestionIDs = []int64{45, 17}
	check(0, 0, 0, 0)
}
