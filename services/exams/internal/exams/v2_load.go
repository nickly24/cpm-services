package exams

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type v2LoadProfile struct {
	Division, Student, Attempt, Assignment                                              int64
	Full, Bank, IndexBank, CountBank, Commissions, Assignments, Attempts, Live, Summary bool
	AssignmentIDs                                                                       []int64
	LatestAppeal                                                                        bool
}

func LoadV2Snapshot(ctx context.Context, q V2Querier, org, id int64) (*Exam, error) {
	return v2Load(ctx, q, org, id, v2LoadProfile{Full: true, Bank: true, Commissions: true, Assignments: true, Attempts: true})
}
func v2Unmarshal(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("corrupt relational exam row: %w", err)
	}
	return nil
}
func v2Tuple(ns ...int64) string {
	v := make([]string, len(ns))
	for i, n := range ns {
		v[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(v, ":")
}
func v2Load(ctx context.Context, q V2Querier, org, id int64, p v2LoadProfile) (*Exam, error) {
	h, err := v2Read(ctx, q, "exam_headers_v2", org, id, "", nil, "")
	if err != nil {
		return nil, err
	}
	if len(h) != 1 {
		return nil, Missing
	}
	e := &Exam{}
	if err = v2Unmarshal(h[0].Data, e); err != nil {
		return nil, err
	}
	e.Divisions = map[int64]*Division{}
	if err = q.QueryRowContext(ctx, "SELECT next_id FROM exam_id_blocks_v2 WHERE organization_id=? AND exam_id=?", org, id).Scan(&e.NextID); err != nil {
		return nil, err
	}
	dr, err := v2Read(ctx, q, "exam_placements_v2", org, id, "", nil, "")
	if err != nil {
		return nil, err
	}
	for _, r := range dr {
		d := &Division{}
		if err = v2Unmarshal(r.Data, d); err != nil {
			return nil, err
		}
		d.Privileges = map[int64]Privilege{}
		e.Divisions[d.ID] = d
	}
	if p.Bank || p.IndexBank || p.CountBank || p.Full {
		rr, er := v2Read(ctx, q, "exam_parts_v2", org, id, "", nil, "")
		if er != nil {
			return nil, er
		}
		for _, r := range rr {
			var v Part
			if er = v2Unmarshal(r.Data, &v); er != nil {
				return nil, er
			}
			e.Parts = append(e.Parts, v)
		}
		if p.CountBank && !p.Bank && !p.IndexBank && !p.Full {
			e.BankCounts = map[int64]int{}
			rr, er := q.QueryContext(ctx, "SELECT part_id,COUNT(*) FROM exam_questions_v2 WHERE organization_id=? AND exam_id=? GROUP BY part_id", org, id)
			if er != nil {
				return nil, er
			}
			for rr.Next() {
				var part int64
				var n int
				if er = rr.Scan(&part, &n); er != nil {
					rr.Close()
					return nil, er
				}
				e.BankCounts[part] = n
			}
			er = rr.Err()
			rr.Close()
			if er != nil {
				return nil, er
			}
		} else {
			projection := ""
			if p.IndexBank && !p.Full {
				projection = "JSON_OBJECT('id',id,'part_id',part_id,'revision',JSON_EXTRACT(data,'$.revision'))"
			}
			rr, er = v2Read(ctx, q, "exam_questions_v2", org, id, "", nil, projection)
			if er != nil {
				return nil, er
			}
			for _, r := range rr {
				var v Question
				if er = v2Unmarshal(r.Data, &v); er != nil {
					return nil, er
				}
				e.Questions = append(e.Questions, v)
			}
		}
	}

	where := ""
	args := []any{}
	if !p.Full && p.Division > 0 {
		where = " AND division_id=?"
		args = append(args, p.Division)
	}
	if p.Attempt > 0 && p.Student == 0 {
		err = q.QueryRowContext(ctx, "SELECT student_account_id FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=?", org, id, p.Division, p.Attempt).Scan(&p.Student)
		if err == sql.ErrNoRows {
			return nil, Missing
		}
		if err != nil {
			return nil, err
		}
	}
	if p.Assignment > 0 && p.Student == 0 {
		err = q.QueryRowContext(ctx, "SELECT student_account_id FROM exam_assignments_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=?", org, id, p.Division, p.Assignment).Scan(&p.Student)
		if err == sql.ErrNoRows {
			return nil, Missing
		}
		if err != nil {
			return nil, err
		}
	}
	if p.Commissions || p.Full {
		rr, er := v2Read(ctx, q, "exam_commissions_v2", org, id, where, args, "")
		if er != nil {
			return nil, er
		}
		cm := map[string]*Commission{}
		for _, r := range rr {
			var v Commission
			if er = v2Unmarshal(r.Data, &v); er != nil {
				return nil, er
			}
			d := e.Divisions[r.num("division_id")]
			if d == nil {
				return nil, fmt.Errorf("orphan commission")
			}
			d.Commissions = append(d.Commissions, v)
		}
		for did, d := range e.Divisions {
			for i := range d.Commissions {
				cm[v2Tuple(did, d.Commissions[i].ID)] = &d.Commissions[i]
			}
		}
		rr, er = v2Read(ctx, q, "exam_commission_members_v2", org, id, where, args, "")
		if er != nil {
			return nil, er
		}
		for _, r := range rr {
			c := cm[v2Tuple(r.num("division_id"), r.num("commission_id"))]
			if c == nil {
				return nil, fmt.Errorf("orphan commission member")
			}
			var m Member
			if er = v2Unmarshal(r.Data, &m); er != nil {
				return nil, er
			}
			c.Members = append(c.Members, m)
		}
	}
	sw, sa := where, append([]any{}, args...)
	if p.Student > 0 && !p.Full {
		sw += " AND student_account_id=?"
		sa = append(sa, p.Student)
	}
	if p.Assignments || p.Full || p.Student > 0 {
		assignmentWhere, assignmentArgs := sw, append([]any{}, sa...)
		if len(p.AssignmentIDs) > 0 {
			assignmentWhere += " AND id IN (" + v2Placeholders(len(p.AssignmentIDs)) + ")"
			for _, id := range p.AssignmentIDs {
				assignmentArgs = append(assignmentArgs, id)
			}
		}
		rr, er := v2Read(ctx, q, "exam_assignments_v2", org, id, assignmentWhere, assignmentArgs, "")
		if er != nil {
			return nil, er
		}
		am := map[string]*Assignment{}
		ids := []any{}
		for _, r := range rr {
			var v Assignment
			if er = v2Unmarshal(r.Data, &v); er != nil {
				return nil, er
			}
			d := e.Divisions[r.num("division_id")]
			if d == nil {
				return nil, fmt.Errorf("orphan assignment")
			}
			d.Assignments = append(d.Assignments, v)
			ids = append(ids, v.ID)
		}
		for did, d := range e.Divisions {
			for i := range d.Assignments {
				am[v2Tuple(did, d.Assignments[i].ID)] = &d.Assignments[i]
			}
		}
		if len(ids) > 0 {
			mw, ma := where, append([]any{}, args...)
			if !p.Full {
				mw += " AND assignment_id IN (" + v2Placeholders(len(ids)) + ")"
				ma = append(ma, ids...)
			}
			rr, er = v2Read(ctx, q, "exam_assignment_members_v2", org, id, mw, ma, "")
			if er != nil {
				return nil, er
			}
			for _, r := range rr {
				a := am[v2Tuple(r.num("division_id"), r.num("assignment_id"))]
				if a == nil {
					return nil, fmt.Errorf("orphan assignment member")
				}
				var m Member
				if er = v2Unmarshal(r.Data, &m); er != nil {
					return nil, er
				}
				a.Members = append(a.Members, m)
			}
		}
	}
	if p.Full || p.Student > 0 || p.Assignments || len(p.AssignmentIDs) > 0 {
		privilegeWhere, privilegeArgs := sw, append([]any{}, sa...)
		if len(p.AssignmentIDs) > 0 {
			students := []any{}
			for _, d := range e.Divisions {
				for _, a := range d.Assignments {
					students = append(students, a.Student.AccountID)
				}
			}
			if len(students) > 0 {
				privilegeWhere += " AND student_account_id IN (" + v2Placeholders(len(students)) + ")"
				privilegeArgs = append(privilegeArgs, students...)
			} else {
				privilegeWhere += " AND 1=0"
			}
		}
		pr, err := v2Read(ctx, q, "exam_privileges_v2", org, id, privilegeWhere, privilegeArgs, "")
		if err != nil {
			return nil, err
		}
		for _, r := range pr {
			var v Privilege
			if err = v2Unmarshal(r.Data, &v); err != nil {
				return nil, err
			}
			d := e.Divisions[r.num("division_id")]
			if d == nil {
				return nil, fmt.Errorf("orphan privilege")
			}
			d.Privileges[r.num("student_account_id")] = v
		}
	}

	if !(p.Attempts || p.Full || p.Student > 0) {
		return e, nil
	}
	attemptWhere, attemptArgs := sw, append([]any{}, sa...)
	if len(p.AssignmentIDs) > 0 {
		attemptWhere += " AND assignment_id IN (" + v2Placeholders(len(p.AssignmentIDs)) + ")"
		for _, id := range p.AssignmentIDs {
			attemptArgs = append(attemptArgs, id)
		}
	}
	ats, err := v2Read(ctx, q, "exam_attempts_v2", org, id, attemptWhere, attemptArgs, "")
	if err != nil {
		return nil, err
	}
	amap := map[string]*Attempt{}
	ids := []any{}
	for _, r := range ats {
		var a Attempt
		if err = v2Unmarshal(r.Data, &a); err != nil {
			return nil, err
		}
		if r.OVStatus.Valid {
			v := r.OVStatus.String
			a.OVStatus = &v
		}
		if r.OVComment.Valid {
			v := r.OVComment.String
			a.OVComment = &v
		}
		a.OVRevision = r.OVRevision
		a.Ready = map[int64]bool{}
		a.ReadyAt = map[int64]time.Time{}
		a.Usage = map[int64]Usage{}
		a.Progress = map[int64]int{}
		a.Cycles = map[int64]int{}
		d := e.Divisions[r.num("division_id")]
		if d == nil {
			return nil, fmt.Errorf("orphan attempt")
		}
		d.Attempts = append(d.Attempts, a)
		ids = append(ids, a.ID)
	}
	for did, d := range e.Divisions {
		for i := range d.Attempts {
			amap[v2Tuple(did, d.Attempts[i].ID)] = &d.Attempts[i]
		}
	}
	aw, aa := where, append([]any{}, args...)
	if !p.Full && len(ids) > 0 {
		aw += " AND attempt_id IN (" + v2Placeholders(len(ids)) + ")"
		aa = append(aa, ids...)
	}
	if len(ids) > 0 {
		members, er := v2Read(ctx, q, "exam_attempt_members_v2", org, id, aw, aa, "")
		if er != nil {
			return nil, er
		}
		for _, r := range members {
			a := amap[v2Tuple(r.num("division_id"), r.num("attempt_id"))]
			if a == nil {
				return nil, fmt.Errorf("orphan attempt member")
			}
			var m v2ReadyMember
			if er = v2Unmarshal(r.Data, &m); er != nil {
				return nil, er
			}
			a.Members = append(a.Members, m.Member)
			if m.ReadySet {
				a.Ready[m.Member.AccountID] = m.Ready
			}
			if m.ReadyAt != nil {
				a.ReadyAt[m.Member.AccountID] = *m.ReadyAt
			}
		}
		defs := map[string]immutableDefinition{}
		for _, a := range amap {
			if a.DefinitionKey == "" {
				continue
			}
			if _, ok := defs[a.DefinitionKey]; ok {
				continue
			}
			def, er := v2LoadDefinition(ctx, q, org, id, a.DefinitionKey, p.Live || p.Summary, p.Summary)
			if er != nil {
				return nil, er
			}
			defs[a.DefinitionKey] = def
		}
		for _, a := range amap {
			if def, ok := defs[a.DefinitionKey]; ok {
				v2RestoreAttemptConfig(a, def.Config)
				a.Parts = def.Parts
				a.Questions = def.Questions
			}
		}
		if !p.Summary {
			cw, ca := aw, append([]any{}, aa...)
			if p.Live && p.Attempt > 0 {
				cw = where + " AND attempt_id=?"
				ca = append(append([]any{}, args...), p.Attempt)
			}
			presented, er := v2Read(ctx, q, "exam_presented_questions_v2", org, id, cw, ca, "")
			if er != nil {
				return nil, er
			}
			pm := map[string]*Presented{}
			for _, r := range presented {
				a := amap[v2Tuple(r.num("division_id"), r.num("attempt_id"))]
				if a == nil {
					return nil, fmt.Errorf("orphan presentation")
				}
				var v Presented
				if er = v2Unmarshal(r.Data, &v); er != nil {
					return nil, er
				}
				if !p.Live {
					for _, q := range a.Questions {
						if q.ID == v.Question.ID {
							v.Question = q
							break
						}
					}
				}
				a.Presented = append(a.Presented, v)
			}
			current := []any{}
			for did, d := range e.Divisions {
				for ai := range d.Attempts {
					a := &d.Attempts[ai]
					for i := range a.Presented {
						pm[v2Tuple(did, a.ID, a.Presented[i].ID)] = &a.Presented[i]
					}
					if len(a.Presented) > 0 {
						last := &a.Presented[len(a.Presented)-1]
						current = append(current, last.ID)
						if p.Live {
							var raw []byte
							er = q.QueryRowContext(ctx, "SELECT data FROM exam_definition_questions_v2 WHERE organization_id=? AND exam_id=? AND definition_key=? AND id=?", org, id, a.DefinitionKey, last.Question.ID).Scan(&raw)
							if er != nil {
								return nil, er
							}
							if er = v2Unmarshal(raw, &last.Question); er != nil {
								return nil, er
							}
						}
					}
				}
			}
			rw, ra := cw, append([]any{}, ca...)
			if p.Live && len(current) > 0 {
				rw += " AND presented_id IN (" + v2Placeholders(len(current)) + ")"
				ra = append(ra, current...)
			}
			rm := map[string]*Round{}
			if !p.Live || len(current) > 0 {
				rounds, er := v2Read(ctx, q, "exam_rounds_v2", org, id, rw, ra, "")
				if er != nil {
					return nil, er
				}
				for _, r := range rounds {
					pr := pm[v2Tuple(r.num("division_id"), r.num("attempt_id"), r.num("presented_id"))]
					if pr == nil {
						return nil, fmt.Errorf("orphan round")
					}
					var v Round
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					v.Votes = map[int64]int{}
					v.VoteTimes = map[int64]time.Time{}
					pr.Rounds = append(pr.Rounds, v)
				}
				for k, pr := range pm {
					for i := range pr.Rounds {
						rm[k+":"+strconv.FormatInt(pr.Rounds[i].ID, 10)] = &pr.Rounds[i]
					}
				}
				votes, er := v2Read(ctx, q, "exam_votes_v2", org, id, rw, ra, "")
				if er != nil {
					return nil, er
				}
				for _, r := range votes {
					rd := rm[v2Tuple(r.num("division_id"), r.num("attempt_id"), r.num("presented_id"), r.num("round_id"))]
					if rd == nil {
						return nil, fmt.Errorf("orphan vote")
					}
					var v v2Vote
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					rd.Votes[r.num("account_id")] = v.Value
					if v.At != nil {
						rd.VoteTimes[r.num("account_id")] = *v.At
					}
				}
			}
		}
		for _, table := range []string{"exam_question_usage_v2", "exam_attempt_part_progress_v2", "exam_attempt_results_v2", "exam_appeals_v2"} {
			if p.LatestAppeal && table == "exam_appeals_v2" {
				for _, d := range e.Divisions {
					for i := range d.Attempts {
						at := &d.Attempts[i]
						var raw []byte
						er := q.QueryRowContext(ctx, "SELECT data FROM exam_appeals_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=? ORDER BY position_no DESC,id DESC LIMIT 1", org, id, d.ID, at.ID).Scan(&raw)
						if er == sql.ErrNoRows {
							continue
						}
						if er != nil {
							return nil, er
						}
						var ap Appeal
						if er = v2Unmarshal(raw, &ap); er != nil {
							return nil, er
						}
						at.Appeals = []Appeal{ap}
					}
				}
				continue
			}
			if p.Summary && table == "exam_question_usage_v2" {
				continue
			}
			rows, er := v2Read(ctx, q, table, org, id, aw, aa, "")
			if er != nil {
				return nil, er
			}
			for _, r := range rows {
				a := amap[v2Tuple(r.num("division_id"), r.num("attempt_id"))]
				if a == nil {
					return nil, fmt.Errorf("orphan attempt child")
				}
				switch table {
				case "exam_question_usage_v2":
					var v Usage
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					a.Usage[r.num("question_id")] = v
				case "exam_attempt_part_progress_v2":
					var v v2Progress
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					if v.Progress != nil {
						a.Progress[r.num("part_id")] = *v.Progress
					}
					if v.Cycle != nil {
						a.Cycles[r.num("part_id")] = *v.Cycle
					}
				case "exam_attempt_results_v2":
					var v v2Result
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					a.RawHalf = v.RawHalf
					a.RoundedTotal = v.RoundedTotal
					a.MaxScore = v.MaxScore
					a.CalculatedGrade = v.CalculatedGrade
					a.Resolution = v.Resolution
				case "exam_appeals_v2":
					var v Appeal
					if er = v2Unmarshal(r.Data, &v); er != nil {
						return nil, er
					}
					a.Appeals = append(a.Appeals, v)
				}
			}
		}
	}
	if p.Summary {
		return e, nil
	}
	outs, err := v2Read(ctx, q, "exam_outside_results_v2", org, id, sw, sa, "")
	if err != nil {
		return nil, err
	}
	for _, r := range outs {
		var v OutsideResult
		if err = v2Unmarshal(r.Data, &v); err != nil {
			return nil, err
		}
		d := e.Divisions[r.num("division_id")]
		if d == nil {
			return nil, fmt.Errorf("orphan outside result")
		}
		d.Outside = append(d.Outside, v)
	}
	return e, nil
}
func v2LoadDefinition(ctx context.Context, q V2Querier, org, id int64, key string, index bool, metadata ...bool) (immutableDefinition, error) {
	out := immutableDefinition{}
	var raw []byte
	err := q.QueryRowContext(ctx, "SELECT data FROM exam_definitions_v2 WHERE organization_id=? AND exam_id=? AND definition_key=?", org, id, key).Scan(&raw)
	if err != nil {
		return out, err
	}
	if err = v2Unmarshal(raw, &out.Config); err != nil {
		return out, err
	}
	parts, err := v2Read(ctx, q, "exam_definition_parts_v2", org, id, " AND definition_key=?", []any{key}, "")
	if err != nil {
		return out, err
	}
	for _, r := range parts {
		var v Part
		if err = v2Unmarshal(r.Data, &v); err != nil {
			return out, err
		}
		out.Parts = append(out.Parts, v)
	}
	if len(metadata) > 0 && metadata[0] {
		return out, nil
	}
	projection := ""
	if index {
		projection = "JSON_OBJECT('id',id,'part_id',part_id,'revision',JSON_EXTRACT(data,'$.revision'))"
	}
	questions, err := v2Read(ctx, q, "exam_definition_questions_v2", org, id, " AND definition_key=?", []any{key}, projection)
	if err != nil {
		return out, err
	}
	for _, r := range questions {
		var v Question
		if err = v2Unmarshal(r.Data, &v); err != nil {
			return out, err
		}
		out.Questions = append(out.Questions, v)
	}
	if !index {
		a := Attempt{Config: out.Config, Parts: out.Parts, Questions: out.Questions}
		actual, er := v2DefinitionKey(&a)
		if er != nil {
			return out, er
		}
		if actual != key {
			// Local V2 fixtures written before the bank/config split retain the old key.
			legacy, er := json.Marshal(out)
			if er != nil {
				return out, er
			}
			hash := sha256.Sum256(legacy)
			if hex.EncodeToString(hash[:]) != key {
				return out, fmt.Errorf("immutable definition checksum mismatch")
			}
		}
	}
	return out, nil
}
