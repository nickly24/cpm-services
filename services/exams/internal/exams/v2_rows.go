package exams

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"
)

type v2Node struct {
	Key, Values []any
	Data        []byte
	Hash        string
}
type v2Rows map[string]map[string]v2Node

func (rows v2Rows) put(table string, key, values []any, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	all, err := json.Marshal([]any{key, values, json.RawMessage(data)})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(all)
	node := v2Node{key, values, data, hex.EncodeToString(sum[:])}
	encoded, _ := json.Marshal(key)
	if rows[table] == nil {
		rows[table] = map[string]v2Node{}
	}
	if old, exists := rows[table][string(encoded)]; exists && old.Hash != node.Hash {
		return fmt.Errorf("conflicting duplicate v2 row in %s (%s)", table, encoded)
	}
	rows[table][string(encoded)] = node
	return nil
}
func v2Key(base []any, more ...any) []any {
	out := append([]any(nil), base...)
	return append(out, more...)
}
func v2MaybeString(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}
func v2MaybeTime(v *time.Time) any {
	if v == nil {
		return nil
	}
	// The indexed DATETIME(6) is deliberately microsecond precision; the JSON
	// vote timestamp retains its original nanoseconds. Do not let MySQL sql_mode
	// choose rounding and make migration hashes environment-dependent.
	return v.UTC().Truncate(time.Microsecond)
}

type v2ReadyMember struct {
	Member   Member     `json:"member"`
	Ready    bool       `json:"ready"`
	ReadySet bool       `json:"ready_set"`
	ReadyAt  *time.Time `json:"ready_at"`
}
type v2Progress struct {
	Progress *int `json:"progress"`
	Cycle    *int `json:"cycle"`
}
type v2Result struct {
	RawHalf         int    `json:"raw_half"`
	RoundedTotal    int    `json:"rounded_total"`
	MaxScore        int    `json:"max_score"`
	CalculatedGrade int    `json:"calculated_grade"`
	Resolution      string `json:"resolution_type"`
}
type v2Vote struct {
	Value int        `json:"value"`
	At    *time.Time `json:"at"`
}

func v2DefinitionKey(a *Attempt) (string, error) {
	if len(a.Parts) == 0 && len(a.Questions) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(immutableDefinition{Config{}, a.Parts, a.Questions})
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// Config belongs to the attempt snapshot, not to the immutable bank identity.
// A single bank is shared across placements even when their windows differ.
func v2RestoreAttemptConfig(a *Attempt, old Config) {
	if reflect.DeepEqual(a.Config, Config{}) {
		a.Config = old
	}
}
func v2AddDefinition(rows v2Rows, e *Exam, a *Attempt, caches ...map[definitionIdentity]string) (string, error) {
	identity := definitionIdentity{parts: len(a.Parts), questions: len(a.Questions)}
	if len(a.Parts) > 0 {
		identity.part = &a.Parts[0]
	}
	if len(a.Questions) > 0 {
		identity.question = &a.Questions[0]
	}
	var cache map[definitionIdentity]string
	if len(caches) > 0 {
		cache = caches[0]
	}
	if key, ok := cache[identity]; ok {
		return key, nil
	}
	key, err := v2DefinitionKey(a)
	if err != nil || key == "" {
		return key, err
	}
	base := []any{e.OrganizationID, e.ID, key}
	encoded, _ := json.Marshal(base)
	if cache != nil {
		cache[identity] = key
	}
	if _, exists := rows["exam_definitions_v2"][string(encoded)]; exists {
		return key, nil
	}
	if err = rows.put("exam_definitions_v2", base, nil, Config{}); err != nil {
		return "", err
	}
	for pos, v := range a.Parts {
		if err = rows.put("exam_definition_parts_v2", v2Key(base, v.ID), []any{pos}, v); err != nil {
			return "", err
		}
	}
	for pos, v := range a.Questions {
		if err = rows.put("exam_definition_questions_v2", v2Key(base, v.ID), []any{v.PartID, pos}, v); err != nil {
			return "", err
		}
	}
	return key, nil
}
func v2AddAttempt(rows v2Rows, e *Exam, d *Division, at *Attempt, position int, definitions bool, caches ...map[definitionIdentity]string) error {
	base := []any{e.OrganizationID, e.ID, d.ID}
	ab := v2Key(base, at.ID)
	a := *at
	key := a.DefinitionKey
	var err error
	if definitions {
		key, err = v2AddDefinition(rows, e, at, caches...)
		if err != nil {
			return err
		}
	}
	a.DefinitionKey = key
	a.Members = nil
	a.Ready = nil
	a.ReadyAt = nil
	a.Parts = nil
	a.Questions = nil
	a.Presented = nil
	a.Usage = nil
	a.Progress = nil
	a.Cycles = nil
	a.Appeals = nil
	a.RawHalf = 0
	a.RoundedTotal = 0
	a.MaxScore = 0
	a.CalculatedGrade = 0
	a.Resolution = ""
	// SQL columns are authoritative for nullable OV, independently versioned from conduct.
	a.OVStatus = nil
	a.OVComment = nil
	a.OVRevision = 0
	if err = rows.put("exam_attempts_v2", ab, []any{at.AssignmentID, at.Student.AccountID, at.HistoryGeneration, at.Status, at.StateVersion, key, v2MaybeString(at.OVStatus), v2MaybeString(at.OVComment), at.OVRevision, position}, a); err != nil {
		return err
	}
	for pos, m := range at.Members {
		ready, set := at.Ready[m.AccountID]
		var ts *time.Time
		if t, ok := at.ReadyAt[m.AccountID]; ok {
			t := t
			ts = &t
		}
		if err = rows.put("exam_attempt_members_v2", v2Key(ab, m.AccountID), []any{pos}, v2ReadyMember{m, ready, set, ts}); err != nil {
			return err
		}
	}
	for _, q := range at.Presented {
		p := q
		p.Rounds = nil
		// A presentation stores identity; immutable definition owns question/answer text.
		p.Question = Question{ID: q.Question.ID, PartID: q.Question.PartID, Revision: q.Question.Revision}
		pb := v2Key(ab, q.ID)
		if err = rows.put("exam_presented_questions_v2", pb, []any{q.Question.ID, q.Sequence, q.Status}, p); err != nil {
			return err
		}
		for _, rd := range q.Rounds {
			r := rd
			r.Votes = nil
			r.VoteTimes = nil
			rb := v2Key(pb, rd.ID)
			if err = rows.put("exam_rounds_v2", rb, []any{rd.Number, rd.Status}, r); err != nil {
				return err
			}
			for account, value := range rd.Votes {
				var t *time.Time
				if ts, ok := rd.VoteTimes[account]; ok {
					ts := ts
					t = &ts
				}
				if err = rows.put("exam_votes_v2", v2Key(rb, account), []any{value, v2MaybeTime(t)}, v2Vote{value, t}); err != nil {
					return err
				}
			}
		}
	}
	for id, u := range at.Usage {
		if err = rows.put("exam_question_usage_v2", v2Key(ab, id), nil, u); err != nil {
			return err
		}
	}
	ids := map[int64]bool{}
	for id := range at.Progress {
		ids[id] = true
	}
	for id := range at.Cycles {
		ids[id] = true
	}
	for id := range ids {
		v := v2Progress{}
		if x, ok := at.Progress[id]; ok {
			x := x
			v.Progress = &x
		}
		if x, ok := at.Cycles[id]; ok {
			x := x
			v.Cycle = &x
		}
		if err = rows.put("exam_attempt_part_progress_v2", v2Key(ab, id), nil, v); err != nil {
			return err
		}
	}
	if err = rows.put("exam_attempt_results_v2", ab, nil, v2Result{at.RawHalf, at.RoundedTotal, at.MaxScore, at.CalculatedGrade, at.Resolution}); err != nil {
		return err
	}
	for pos, a := range at.Appeals {
		if err = rows.put("exam_appeals_v2", v2Key(ab, a.ID), []any{pos}, a); err != nil {
			return err
		}
	}
	return nil
}
func v2BuildRows(e *Exam) (v2Rows, error) {
	rows := v2Rows{}
	cache := map[definitionIdentity]string{}
	base := []any{e.OrganizationID, e.ID}
	meta := *e
	meta.Parts = nil
	meta.Questions = nil
	meta.Divisions = nil
	if err := rows.put("exam_headers_v2", base, []any{e.OwnerDivisionID, e.DirectionID, e.Name, e.Kind}, meta); err != nil {
		return nil, err
	}
	// Current bank is one immutable definition shared by all subsequent starts.
	live := Attempt{Config: Config{}, Parts: e.Parts, Questions: e.Questions}
	if _, err := v2AddDefinition(rows, e, &live, cache); err != nil {
		return nil, err
	}
	for pos, v := range e.Parts {
		if err := rows.put("exam_parts_v2", v2Key(base, v.ID), []any{pos}, v); err != nil {
			return nil, err
		}
	}
	for pos, v := range e.Questions {
		if err := rows.put("exam_questions_v2", v2Key(base, v.ID), []any{v.PartID, pos}, v); err != nil {
			return nil, err
		}
	}
	for _, d := range e.Divisions {
		db := v2Key(base, d.ID)
		meta := *d
		meta.Commissions = nil
		meta.Assignments = nil
		meta.Attempts = nil
		meta.Privileges = nil
		meta.Outside = nil
		live := Attempt{Config: d.Config, Parts: e.Parts, Questions: e.Questions}
		definition, err := v2AddDefinition(rows, e, &live, cache)
		if err != nil {
			return nil, err
		}
		if err := rows.put("exam_placements_v2", db, []any{definition}, meta); err != nil {
			return nil, err
		}
		for pos, c := range d.Commissions {
			v := c
			v.Members = nil
			if err := rows.put("exam_commissions_v2", v2Key(db, c.ID), []any{pos}, v); err != nil {
				return nil, err
			}
			for mp, m := range c.Members {
				if err := rows.put("exam_commission_members_v2", v2Key(db, c.ID, m.AccountID), []any{mp}, m); err != nil {
					return nil, err
				}
			}
		}
		for pos, a := range d.Assignments {
			v := a
			v.Members = nil
			if err := rows.put("exam_assignments_v2", v2Key(db, a.ID), []any{a.Student.AccountID, a.AttemptNo, a.HistoryGeneration, pos}, v); err != nil {
				return nil, err
			}
			for mp, m := range a.Members {
				if err := rows.put("exam_assignment_members_v2", v2Key(db, a.ID, m.AccountID), []any{mp}, m); err != nil {
					return nil, err
				}
			}
		}
		for id, p := range d.Privileges {
			if err := rows.put("exam_privileges_v2", v2Key(db, id), nil, p); err != nil {
				return nil, err
			}
		}
		for pos := range d.Attempts {
			if err := v2AddAttempt(rows, e, d, &d.Attempts[pos], pos, true, cache); err != nil {
				return nil, err
			}
		}
		for pos, v := range d.Outside {
			if err := rows.put("exam_outside_results_v2", v2Key(db, v.ID), []any{v.Student.AccountID, pos}, v); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}
func v2SortedTables(rows v2Rows) []string {
	names := make([]string, 0, len(rows))
	for k := range rows {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
func v2ValidateRows(rows v2Rows) error {
	for table, nodes := range rows {
		def, ok := v2Tables[table]
		if !ok {
			return fmt.Errorf("unknown v2 table %s", table)
		}
		for _, node := range nodes {
			if len(node.Key) != len(def.Keys) || len(node.Values) != len(def.Columns) {
				return fmt.Errorf("v2 row shape %s: %d/%d keys %d/%d values", table, len(node.Key), len(def.Keys), len(node.Values), len(def.Columns))
			}
		}
	}
	return nil
}
