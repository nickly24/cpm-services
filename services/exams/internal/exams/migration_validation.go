package exams

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"unicode/utf8"
)

// MigrationValidation contains no question text, names, comments or credentials.
type MigrationValidation struct {
	BusinessHash string           `json:"business_hash"`
	Counts       map[string]int64 `json:"counts"`
}

// Safe diagnostic: identifiers and fixed validation codes only, never data.
type MigrationValidationError struct {
	Path string `json:"path"`
	Code string `json:"code"`
}

func (e *MigrationValidationError) Error() string {
	return fmt.Sprintf("migration source %s: %s", e.Path, e.Code)
}

func migrationInvalid(path, code string) error {
	return &MigrationValidationError{Path: path, Code: code}
}

// ValidateMigrationSource accepts both original embedded snapshots and compact
// document_version=1. It never runs domain commands or repairs source data.
func ValidateMigrationSource(raw []byte, nextID, revision, org, exam int64) (*Exam, MigrationValidation, error) {
	result := MigrationValidation{Counts: map[string]int64{}}
	if len(raw) == 0 || len(raw) > 40<<20 {
		return nil, result, migrationInvalid("document", "invalid_size")
	}
	var wire examDocument
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return nil, result, migrationInvalid("document", "invalid_or_unknown_fields")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, result, migrationInvalid("document", "trailing_data")
	}
	e, err := decodeExam(raw, nextID)
	if err != nil {
		return nil, result, migrationInvalid("document", "invalid_version_or_immutable_definition")
	}
	if org < 1 || exam < 1 || e.OrganizationID != org || e.ID != exam || e.Revision != revision || revision < 1 || nextID < 0 {
		return nil, result, migrationInvalid("catalog", "identity_or_revision_mismatch")
	}
	if !oneOf(e.Kind, "classic", "outside_lms") || e.OwnerDivisionID < 1 || e.Divisions[e.OwnerDivisionID] == nil {
		return nil, result, migrationInvalid("exam", "invalid_type_or_owner")
	}
	highest := int64(0)
	allocated := map[int64]string{}
	alloc := func(id int64, kind, path string, reusable bool) error {
		if id < 1 {
			return migrationInvalid(path, "invalid_id")
		}
		if id > highest {
			highest = id
		}
		if prev, ok := allocated[id]; ok && (!reusable || prev != kind) {
			return migrationInvalid(path, "duplicate_public_id")
		}
		allocated[id] = kind
		return nil
	}
	members := func(list []Member, path string) (map[int64]bool, error) {
		ids := map[int64]bool{}
		if len(list) < 1 || len(list) > 6 {
			return nil, migrationInvalid(path, "invalid_commission_size")
		}
		for _, m := range list {
			if m.AccountID < 1 || ids[m.AccountID] {
				return nil, migrationInvalid(path, "duplicate_or_invalid_member")
			}
			ids[m.AccountID] = true
		}
		return ids, nil
	}
	bank := func(parts []Part, questions []Question, path string) (map[int64]Part, map[int64]Question, error) {
		ps := map[int64]Part{}
		qs := map[int64]Question{}
		for _, p := range parts {
			if _, ok := ps[p.ID]; ok {
				return nil, nil, migrationInvalid(path, "duplicate_part")
			}
			if er := alloc(p.ID, "part", path, true); er != nil {
				return nil, nil, er
			}
			ps[p.ID] = p
		}
		for _, q := range questions {
			if _, ok := qs[q.ID]; ok {
				return nil, nil, migrationInvalid(path, "duplicate_question")
			}
			if _, ok := ps[q.PartID]; !ok {
				return nil, nil, migrationInvalid(path, "question_without_part")
			}
			if er := alloc(q.ID, "question", path, true); er != nil {
				return nil, nil, er
			}
			qs[q.ID] = q
		}
		return ps, qs, nil
	}
	if _, _, err = bank(e.Parts, e.Questions, "bank"); err != nil {
		return nil, result, err
	}
	result.Counts["parts"] = int64(len(e.Parts))
	result.Counts["questions"] = int64(len(e.Questions))
	result.Counts["placements"] = int64(len(e.Divisions))
	for did, d := range e.Divisions {
		path := "division/" + strconv.FormatInt(did, 10)
		if d == nil || did < 1 || d.ID != did {
			return nil, result, migrationInvalid(path, "invalid_division_identity")
		}
		for _, c := range d.Commissions {
			if err = alloc(c.ID, "commission", path, false); err != nil {
				return nil, result, err
			}
			if _, err = members(c.Members, path+"/commission"); err != nil {
				return nil, result, err
			}
			result.Counts["commissions"]++
			result.Counts["commission_members"] += int64(len(c.Members))
		}
		assignments := map[int64]Assignment{}
		studentSlots := map[string]bool{}
		for _, as := range d.Assignments {
			if err = alloc(as.ID, "assignment", path, false); err != nil {
				return nil, result, err
			}
			if as.Student.AccountID < 1 || as.HistoryGeneration < 1 || as.AttemptNo < 1 || as.AttemptNo > 2 {
				return nil, result, migrationInvalid(path, "invalid_assignment_identity")
			}
			slot := fmt.Sprintf("%d/%d/%d", as.Student.AccountID, as.HistoryGeneration, as.AttemptNo)
			if studentSlots[slot] {
				return nil, result, migrationInvalid(path, "duplicate_student_assignment")
			}
			studentSlots[slot] = true
			if _, err = members(as.Members, path+"/assignment"); err != nil {
				return nil, result, err
			}
			assignments[as.ID] = as
			result.Counts["assignments"]++
			result.Counts["assignment_members"] += int64(len(as.Members))
		}
		attemptSlots := map[int64]bool{}
		for _, at := range d.Attempts {
			ap := path + "/attempt/" + strconv.FormatInt(at.ID, 10)
			if err = alloc(at.ID, "attempt", ap, false); err != nil {
				return nil, result, err
			}
			as, ok := assignments[at.AssignmentID]
			if !ok || attemptSlots[at.AssignmentID] || as.Student.AccountID != at.Student.AccountID || as.HistoryGeneration != at.HistoryGeneration || as.AttemptNo != at.AttemptNo {
				return nil, result, migrationInvalid(ap, "assignment_mismatch")
			}
			attemptSlots[at.AssignmentID] = true
			mids, er := members(at.Members, ap)
			if er != nil {
				return nil, result, er
			}
			if !oneOf(at.Status, "pending_ready", "in_progress", "completed") || !oneOf(at.Phase, "preparation", "regular_questions", "tie_breaker", "completed") || at.StateVersion < 1 || at.ResultVersion < 1 || at.OVRevision < 0 {
				return nil, result, migrationInvalid(ap, "invalid_state")
			}
			if at.OVStatus != nil && !oneOf(*at.OVStatus, "accepted", "remarks", "missing") {
				return nil, result, migrationInvalid(ap, "invalid_ov_status")
			}
			if at.OVComment != nil && (at.OVStatus == nil || *at.OVStatus != "remarks" || !utf8.ValidString(*at.OVComment) || utf8.RuneCountInString(*at.OVComment) > 2000 || len(*at.OVComment) > 8000) {
				return nil, result, migrationInvalid(ap, "invalid_ov_comment")
			}
			for account := range at.Ready {
				if !mids[account] {
					return nil, result, migrationInvalid(ap, "foreign_readiness")
				}
			}
			for account := range at.ReadyAt {
				if !mids[account] {
					return nil, result, migrationInvalid(ap, "foreign_readiness_time")
				}
			}
			if at.Status == "pending_ready" {
				if at.StartedAt != nil || at.CompletedAt != nil || len(at.Presented) > 0 || len(at.Parts) > 0 || len(at.Questions) > 0 {
					return nil, result, migrationInvalid(ap, "pending_attempt_has_snapshot")
				}
			} else if at.StartedAt == nil || len(at.Parts) == 0 || len(at.Questions) == 0 || len(at.Presented) == 0 {
				return nil, result, migrationInvalid(ap, "started_attempt_missing_snapshot")
			}
			if (at.Status == "completed") != (at.CompletedAt != nil) {
				return nil, result, migrationInvalid(ap, "completion_timestamp_mismatch")
			}
			ps, qs, er := bank(at.Parts, at.Questions, ap+"/snapshot")
			if er != nil {
				return nil, result, er
			}
			for qid := range at.Usage {
				if _, ok := qs[qid]; !ok {
					return nil, result, migrationInvalid(ap, "usage_without_question")
				}
			}
			for pid := range at.Progress {
				if _, ok := ps[pid]; !ok {
					return nil, result, migrationInvalid(ap, "progress_without_part")
				}
			}
			for pid := range at.Cycles {
				if _, ok := ps[pid]; !ok {
					return nil, result, migrationInvalid(ap, "cycle_without_part")
				}
			}
			presented := map[int64]bool{}
			for qi, pq := range at.Presented {
				pp := ap + "/presented/" + strconv.FormatInt(pq.ID, 10)
				if err = alloc(pq.ID, "presented", pp, false); err != nil {
					return nil, result, err
				}
				if pq.Sequence != qi+1 || !oneOf(pq.Status, "open", "consensus", "replaced") || !oneOf(pq.Purpose, "regular", "tie_breaker") {
					return nil, result, migrationInvalid(pp, "invalid_sequence_or_status")
				}
				source, ok := qs[pq.Question.ID]
				if !ok || !reflect.DeepEqual(source, pq.Question) {
					return nil, result, migrationInvalid(pp, "question_snapshot_mismatch")
				}
				if pq.ReplacesID != 0 && !presented[pq.ReplacesID] {
					return nil, result, migrationInvalid(pp, "replacement_without_predecessor")
				}
				presented[pq.ID] = true
				if len(pq.Rounds) == 0 {
					return nil, result, migrationInvalid(pp, "question_without_round")
				}
				for ri, round := range pq.Rounds {
					rp := pp + "/round/" + strconv.FormatInt(round.ID, 10)
					if err = alloc(round.ID, "round", rp, false); err != nil {
						return nil, result, err
					}
					if round.Number != ri+1 || !oneOf(round.Status, "open", "disputed", "consensus", "voided") {
						return nil, result, migrationInvalid(rp, "invalid_round_number_or_status")
					}
					if round.Consensus != nil && (*round.Consensus < 0 || *round.Consensus > 2) {
						return nil, result, migrationInvalid(rp, "invalid_consensus")
					}
					for account, vote := range round.Votes {
						if !mids[account] || vote < 0 || vote > 2 {
							return nil, result, migrationInvalid(rp, "invalid_vote")
						}
					}
					for account := range round.VoteTimes {
						if _, ok := round.Votes[account]; !ok {
							return nil, result, migrationInvalid(rp, "timestamp_without_vote")
						}
					}
					result.Counts["rounds"]++
					result.Counts["votes"] += int64(len(round.Votes))
				}
				result.Counts["presented_questions"]++
			}
			for _, appeal := range at.Appeals {
				if err = alloc(appeal.ID, "appeal", ap, false); err != nil {
					return nil, result, err
				}
				if appeal.ActorID < 1 || appeal.Grade < 0 || appeal.Grade > 5 || appeal.PreviousGrade < 0 || appeal.PreviousGrade > 5 {
					return nil, result, migrationInvalid(ap, "invalid_appeal")
				}
			}
			result.Counts["attempts"]++
			result.Counts["attempts_"+at.Status]++
			result.Counts["attempt_members"] += int64(len(at.Members))
			result.Counts["appeals"] += int64(len(at.Appeals))
			result.Counts["usage"] += int64(len(at.Usage))
			result.Counts["progress"] += int64(len(at.Progress))
			result.Counts["cycles"] += int64(len(at.Cycles))
		}
		students := map[int64]bool{}
		for _, r := range d.Outside {
			if err = alloc(r.ID, "outside_result", path, false); err != nil {
				return nil, result, err
			}
			if r.Student.AccountID < 1 || students[r.Student.AccountID] || r.Grade < 0 || r.Grade > 5 {
				return nil, result, migrationInvalid(path, "invalid_outside_result")
			}
			students[r.Student.AccountID] = true
			result.Counts["outside_results"]++
		}
	}
	if highest > nextID {
		return nil, result, migrationInvalid("catalog", "allocator_below_existing_id")
	}
	// Building normalized keys detects key collisions that could otherwise collapse
	// separate source records. This is a read-only preparation, never SQL writes.
	if _, err = v2BuildRows(e); err != nil {
		return nil, result, err
	}
	result.BusinessHash, err = MigrationBusinessHash(e)
	return e, result, err
}

// MigrationBusinessHash compares an independent business projection. Rebuilt
// content-addressed banks keep 500 attempts sharing one bank from expanding into
// millions of duplicate question objects during verification. Each attempt keeps
// its own immutable configuration; persistence definition keys are never trusted.
func MigrationBusinessHash(e *Exam) (string, error) {
	if e == nil {
		return "", migrationInvalid("exam", "nil")
	}
	type bank struct {
		Parts     []Part     `json:"parts"`
		Questions []Question `json:"questions"`
	}
	type identity struct {
		part             *Part
		question         *Question
		parts, questions int
	}
	banks := map[string]bank{}
	cache := map[identity]string{}
	project := *e
	project.Divisions = make(map[int64]*Division, len(e.Divisions))
	for id, division := range e.Divisions {
		if division == nil {
			return "", migrationInvalid("division", "nil")
		}
		d := *division
		d.Attempts = append([]Attempt(nil), division.Attempts...)
		for i := range d.Attempts {
			at := &d.Attempts[i]
			at.DefinitionKey = ""
			if len(at.Parts) > 0 || len(at.Questions) > 0 {
				key := identity{parts: len(at.Parts), questions: len(at.Questions)}
				if len(at.Parts) > 0 {
					key.part = &at.Parts[0]
				}
				if len(at.Questions) > 0 {
					key.question = &at.Questions[0]
				}
				hash, ok := cache[key]
				if !ok {
					value := bank{at.Parts, at.Questions}
					raw, err := json.Marshal(value)
					if err != nil {
						return "", err
					}
					normalized, err := migrationCanonicalValue(raw)
					if err != nil {
						return "", err
					}
					raw, err = json.Marshal(normalized)
					if err != nil {
						return "", err
					}
					sum := sha256.Sum256(raw)
					hash = hex.EncodeToString(sum[:])
					banks[hash] = value
					cache[key] = hash
				}
				at.DefinitionKey = hash
			}
			at.Parts = nil
			at.Questions = nil
		}
		project.Divisions[id] = &d
	}
	raw, err := json.Marshal(struct {
		Exam   Exam            `json:"exam"`
		Banks  map[string]bank `json:"banks"`
		NextID int64           `json:"allocator_next_id"`
	}{project, banks, e.NextID})
	if err != nil {
		return "", err
	}
	value, err := migrationCanonicalValue(raw)
	if err != nil {
		return "", err
	}
	raw, err = json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
func migrationCanonicalValue(raw []byte) (any, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return migrationEmptyCollections(value), nil
}
func migrationEmptyCollections(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return nil
		}
		for k, x := range v {
			v[k] = migrationEmptyCollections(x)
		}
		return v
	case []any:
		if len(v) == 0 {
			return nil
		}
		for i, x := range v {
			v[i] = migrationEmptyCollections(x)
		}
		return v
	default:
		return value
	}
}
