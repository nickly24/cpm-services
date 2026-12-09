package tests

import (
	"context"
	"errors"
	"fmt"
	"go.mongodb.org/mongo-driver/v2/bson"
	"net/http"
	"strings"
	"time"
)

// Core IDs are positive. This direction is local to the Tests catalog.
const complexDirectionID int64 = -1

var complexDirection = Reference{ID: complexDirectionID, Name: "Комплексные мультитесты", Active: true}

type MultiSource struct {
	TestID bson.ObjectID `json:"test_id" bson:"test_id"`
	Count  int           `json:"count" bson:"count"`
}
type MultiDefinition struct {
	Mode    string        `json:"mode" bson:"mode"`
	Sources []MultiSource `json:"sources" bson:"sources"`
}
type MultiDTO struct {
	Title            string          `json:"title"`
	Description      string          `json:"description"`
	DirectionID      int64           `json:"direction_id"`
	Definition       MultiDefinition `json:"definition"`
	Settings         Settings        `json:"settings"`
	ExpectedRevision int64           `json:"expected_revision"`
}
type IssuedOrigin struct {
	TestID     bson.ObjectID `bson:"test_id"`
	VersionID  bson.ObjectID `bson:"version_id"`
	QuestionID int64         `bson:"question_id"`
}

// Entries are indexed by session-local question ID minus one.
type IssuedMulti struct {
	Questions []Question     `bson:"questions"`
	Origins   []IssuedOrigin `bson:"origins"`
}

func catalogQuestionCount() bson.M {
	return bson.M{"$cond": bson.A{bson.M{"$ifNull": bson.A{"$multitest", false}}, bson.M{"$sum": "$multitest.sources.count"}, catalogSize("$questions")}}
}
func (d Document) questionCount() int {
	if d.Multi == nil {
		return len(d.Questions)
	}
	count := 0
	for _, s := range d.Multi.Sources {
		count += s.Count
	}
	return count
}
func (s *Server) testReferences(ctx context.Context, org int64, divisions []int64, direction int64) (References, error) {
	if direction != complexDirectionID {
		return s.Dependencies.References(ctx, org, divisions, &direction)
	}
	refs, err := s.Dependencies.References(ctx, org, divisions, nil)
	refs.Direction = &complexDirection
	return refs, err
}
func (s *Server) catalogReferences(ctx context.Context, org int64, divisions, directions []int64) (References, error) {
	actual := make([]int64, 0, len(directions))
	for _, id := range directions {
		if id != complexDirectionID {
			actual = append(actual, id)
		}
	}
	refs, err := s.Dependencies.ReferencesBatch(ctx, org, divisions, actual)
	if len(actual) != len(directions) {
		refs.Directions = append(refs.Directions, complexDirection)
	}
	return refs, err
}
func (s *Server) multiQuestions(ctx context.Context, doc Document, draw bool) (IssuedMulti, error) {
	var issued IssuedMulti
	seen := map[bson.ObjectID]bool{}
	for _, spec := range doc.Multi.Sources {
		if spec.TestID.IsZero() || seen[spec.TestID] || spec.Count < 1 {
			return issued, bad("invalid_multitest_source")
		}
		seen[spec.TestID] = true
		src, err := s.Store.Get(ctx, doc.OrganizationID, spec.TestID)
		if err != nil && !errors.Is(err, missing) {
			return issued, err
		}
		reason := ""
		switch {
		case err != nil || src.Placement(doc.OwnerDivisionID) == nil || src.Multi != nil:
			reason = "недоступен в подразделении"
		case src.Archived:
			reason = "в архиве"
		case doc.Multi.Mode == "thematic" && src.DirectionID != doc.DirectionID:
			reason = "из другого направления"
		case spec.Count > len(src.Questions):
			reason = fmt.Sprintf("доступно %d из %d вопросов", len(src.Questions), spec.Count)
		}
		if reason != "" {
			return issued, conflict(fmt.Sprintf("Источник %s: %s", spec.TestID.Hex(), reason))
		}
		if !draw {
			continue
		}
		order, err := drawQuestionOrder(src.Questions, &spec.Count)
		if err != nil {
			return issued, err
		}
		selected, err := selectedQuestions(src.Questions, order, func(q Question) int64 { return q.QuestionID })
		if err != nil {
			return issued, err
		}
		for _, q := range selected {
			issued.Origins = append(issued.Origins, IssuedOrigin{src.ID, src.ContentVersionID, q.QuestionID})
			q.QuestionID = int64(len(issued.Questions) + 1)
			q.Points = 1
			issued.Questions = append(issued.Questions, q)
		}
	}
	return issued, nil
}
func (s *Server) multiSave(r *http.Request, a Actor, division int64) (any, int, error) {
	if !a.Can(true) {
		return nil, 0, denied
	}
	var in MultiDTO
	if err := decode(r, &in); err != nil {
		return nil, 0, err
	}
	if !validText(in.Title, 200, true) || !validText(in.Description, 2000, false) || len(in.Definition.Sources) == 0 {
		return nil, 0, bad("invalid_multitest")
	}
	if in.Definition.Mode == "complex" {
		in.DirectionID = complexDirectionID
	} else if in.Definition.Mode != "thematic" || in.DirectionID <= 0 {
		return nil, 0, bad("invalid_multitest_direction")
	}
	if in.Settings.QuestionLimit != nil {
		return nil, 0, bad("invalid_question_limit")
	}
	if err := validateSettings(in.Settings); err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	var doc Document
	if r.Method == http.MethodPost {
		id, hash, err := operation(r, a, in)
		if err != nil {
			return nil, 0, err
		}
		if body, code, err, found := s.replay(r, a, id, hash, division); found {
			return body, code, err
		}
		doc = Document{ID: id, OperationHash: hash, OrganizationID: a.OrganizationID, OwnerDivisionID: division, Revision: 1, CreatedBy: a.AccountID, UpdatedBy: a.AccountID, CreatedAt: now, UpdatedAt: now, Placements: []Placement{{DivisionID: division, AddedAt: now, AddedBy: a.AccountID}}}
	} else {
		var err error
		doc, err = s.load(r, a)
		if err != nil {
			return nil, 0, err
		}
		if doc.OwnerDivisionID != division || doc.Multi == nil || !doc.Editable(a) {
			return nil, 0, missing
		}
		if doc.Archived {
			return nil, 0, conflict("test_archived")
		}
		if err = checkRevision(doc.Revision, in.ExpectedRevision); err != nil {
			return nil, 0, err
		}
	}
	refs, err := s.testReferences(r.Context(), a.OrganizationID, []int64{division}, in.DirectionID)
	if err != nil {
		return nil, 0, err
	}
	if !refs.Direction.Active || !refs.Divisions[0].Active {
		return nil, 0, conflict("direction_archived")
	}
	doc.Title, doc.Description = strings.TrimSpace(in.Title), strings.TrimSpace(in.Description)
	doc.DirectionID, doc.Multi = in.DirectionID, &in.Definition
	p := doc.Placement(division)
	p.Settings, p.UpdatedAt, p.UpdatedBy = in.Settings, now, a.AccountID
	if _, err = s.multiQuestions(r.Context(), doc, false); err != nil {
		return nil, 0, err
	}
	code := 200
	if r.Method == http.MethodPost {
		var replay bool
		doc, replay, err = s.Store.Insert(r.Context(), doc)
		if !replay {
			code = 201
		}
	} else {
		doc, err = s.Store.Save(r.Context(), doc, in.ExpectedRevision, a.AccountID)
	}
	if err != nil {
		return nil, 0, err
	}
	return s.mutationResult(r, a, doc, division, code)
}
