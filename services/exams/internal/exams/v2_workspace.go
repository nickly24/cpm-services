package exams

import (
	"context"
	"database/sql"
	"time"
)

// v2ThinAttempt never loads a bank, protocol, votes, other pupils, or appeals.
// It is sufficient for access checks and the frequently polled state digest.
func v2ThinAttempt(ctx context.Context, q V2Querier, org, id, division, attempt int64, state bool) (*Exam, error) {
	return v2ReadAttempt(ctx, q, org, id, division, attempt, state, nil)
}

// A mutation locks only the attempt row, even though it also reads metadata.
func v2ReadAttempt(ctx context.Context, q V2Querier, org, id, division, attempt int64, state bool, position *int) (*Exam, error) {
	columns := "h.data,p.data,a.data,a.ov_revision"
	if !state {
		columns += ",a.ov_status,a.ov_comment"
	}
	lock := ""
	if position != nil {
		columns += ",a.position_no"
		lock = " FOR UPDATE OF a"
	}
	row := q.QueryRowContext(ctx, "SELECT "+columns+" FROM exam_attempts_v2 a JOIN exam_headers_v2 h ON h.organization_id=a.organization_id AND h.exam_id=a.exam_id JOIN exam_placements_v2 p ON p.organization_id=a.organization_id AND p.exam_id=a.exam_id AND p.division_id=a.division_id WHERE a.organization_id=? AND a.exam_id=? AND a.division_id=? AND a.id=?"+lock, org, id, division, attempt)
	var hm, dm, am []byte
	var rev int64
	var ov, comment sql.NullString
	dest := []any{&hm, &dm, &am, &rev}
	if !state {
		dest = append(dest, &ov, &comment)
	}
	if position != nil {
		dest = append(dest, position)
	}
	if err := row.Scan(dest...); err != nil {
		if err == sql.ErrNoRows {
			return nil, Missing
		}
		return nil, err
	}
	e := &Exam{}
	d := &Division{}
	a := Attempt{}
	for _, v := range []struct {
		data   []byte
		target any
	}{{hm, e}, {dm, d}, {am, &a}} {
		if err := v2Unmarshal(v.data, v.target); err != nil {
			return nil, err
		}
	}
	a.OVRevision = rev
	if ov.Valid {
		v := ov.String
		a.OVStatus = &v
	}
	if comment.Valid {
		v := comment.String
		a.OVComment = &v
	}
	a.Ready = map[int64]bool{}
	a.ReadyAt = map[int64]time.Time{}
	a.Progress = map[int64]int{}
	a.Cycles = map[int64]int{}
	a.Usage = map[int64]Usage{}
	rows, err := v2Read(ctx, q, "exam_attempt_members_v2", org, id, " AND division_id=? AND attempt_id=?", []any{division, attempt}, "")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		var m v2ReadyMember
		if err = v2Unmarshal(r.Data, &m); err != nil {
			return nil, err
		}
		a.Members = append(a.Members, m.Member)
		if m.ReadySet {
			a.Ready[m.Member.AccountID] = m.Ready
		}
		if m.ReadyAt != nil {
			a.ReadyAt[m.Member.AccountID] = *m.ReadyAt
		}
	}
	d.Privileges = map[int64]Privilege{}
	d.Attempts = []Attempt{a}
	e.Divisions = map[int64]*Division{division: d}
	if state {
		var presented int64
		var round sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT p.id, (SELECT r.id FROM exam_rounds_v2 r
			WHERE r.organization_id=p.organization_id AND r.exam_id=p.exam_id AND r.division_id=p.division_id
			  AND r.attempt_id=p.attempt_id AND r.presented_id=p.id ORDER BY r.round_no DESC LIMIT 1)
			FROM exam_presented_questions_v2 p
			WHERE p.organization_id=? AND p.exam_id=? AND p.division_id=? AND p.attempt_id=?
			ORDER BY p.sequence_no DESC LIMIT 1`, org, id, division, attempt).Scan(&presented, &round)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil {
			current := Presented{ID: presented}
			if round.Valid {
				current.Rounds = []Round{{ID: round.Int64}}
			}
			d.Attempts[0].Presented = []Presented{current}
		}
	}
	return e, nil
}
func v2FillStudentAssignments(ctx context.Context, q V2Querier, e *Exam, d *Division, student int64) error {
	rr, err := v2Read(ctx, q, "exam_assignments_v2", e.OrganizationID, e.ID, " AND division_id=? AND student_account_id=?", []any{d.ID, student}, "")
	if err != nil {
		return err
	}
	ids := []any{}
	for _, r := range rr {
		var a Assignment
		if err = v2Unmarshal(r.Data, &a); err != nil {
			return err
		}
		d.Assignments = append(d.Assignments, a)
		ids = append(ids, a.ID)
	}
	if len(ids) > 0 {
		rr, err = v2Read(ctx, q, "exam_assignment_members_v2", e.OrganizationID, e.ID, " AND division_id=? AND assignment_id IN ("+v2Placeholders(len(ids))+")", append([]any{d.ID}, ids...), "")
		if err != nil {
			return err
		}
		for _, r := range rr {
			var m Member
			if err = v2Unmarshal(r.Data, &m); err != nil {
				return err
			}
			for i := range d.Assignments {
				if d.Assignments[i].ID == r.num("assignment_id") {
					d.Assignments[i].Members = append(d.Assignments[i].Members, m)
					break
				}
			}
		}
	}
	return nil
}

// Workspace and OV materialize one current question, at most two rounds and
// twelve votes. Immutable bank definitions contribute only config and parts.
func v2Workspace(ctx context.Context, q V2Querier, org, id, division, attempt int64) (*Exam, error) {
	e, err := v2ThinAttempt(ctx, q, org, id, division, attempt, false)
	if err != nil {
		return nil, err
	}
	d := e.Divisions[division]
	at := &d.Attempts[0]
	if err = v2FillStudentAssignments(ctx, q, e, d, at.Student.AccountID); err != nil {
		return nil, err
	}
	if at.Status == "pending_ready" {
		bank, er := v2Load(ctx, q, org, id, v2LoadProfile{Division: division, CountBank: true})
		if er != nil {
			return nil, er
		}
		e.Parts = bank.Parts
		e.BankCounts = bank.BankCounts
		var raw []byte
		er = q.QueryRowContext(ctx, "SELECT data FROM exam_privileges_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND student_account_id=?", org, id, division, at.Student.AccountID).Scan(&raw)
		if er != nil && er != sql.ErrNoRows {
			return nil, er
		}
		if er == nil {
			var p Privilege
			if er = v2Unmarshal(raw, &p); er != nil {
				return nil, er
			}
			d.Privileges[at.Student.AccountID] = p
		}
	}
	if at.DefinitionKey != "" {
		def, er := v2LoadDefinition(ctx, q, org, id, at.DefinitionKey, true, true)
		if er != nil {
			return nil, er
		}
		v2RestoreAttemptConfig(at, def.Config)
		at.Parts = def.Parts
	}
	if err := v2ReadProgress(ctx, q, org, id, division, attempt, at); err != nil {
		return nil, err
	}
	var raw []byte
	err = q.QueryRowContext(ctx, "SELECT data FROM exam_attempt_results_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?", org, id, division, attempt).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var result v2Result
	if err = v2Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	at.RawHalf = result.RawHalf
	at.RoundedTotal = result.RoundedTotal
	at.MaxScore = result.MaxScore
	at.CalculatedGrade = result.CalculatedGrade
	at.Resolution = result.Resolution
	if at.Status == "completed" {
		err = q.QueryRowContext(ctx, "SELECT data FROM exam_appeals_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=? ORDER BY position_no DESC LIMIT 1", org, id, division, attempt).Scan(&raw)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil {
			var ap Appeal
			if err = v2Unmarshal(raw, &ap); err != nil {
				return nil, err
			}
			at.Appeals = []Appeal{ap}
		}
		var n int
		if err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM exam_presented_questions_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?", org, id, division, attempt).Scan(&n); err != nil {
			return nil, err
		}
		at.ProjectedQuestionCount = &n
	}
	var pdata, qdata []byte
	err = q.QueryRowContext(ctx, "SELECT p.data,q.data FROM exam_presented_questions_v2 p JOIN exam_definition_questions_v2 q ON q.organization_id=p.organization_id AND q.exam_id=p.exam_id AND q.definition_key=? AND q.id=p.question_id WHERE p.organization_id=? AND p.exam_id=? AND p.division_id=? AND p.attempt_id=? ORDER BY p.sequence_no DESC LIMIT 1", at.DefinitionKey, org, id, division, attempt).Scan(&pdata, &qdata)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if err == nil {
		var pr Presented
		if err = v2Unmarshal(pdata, &pr); err != nil {
			return nil, err
		}
		if err = v2Unmarshal(qdata, &pr.Question); err != nil {
			return nil, err
		}
		rr, er := q.QueryContext(ctx, "SELECT data FROM exam_rounds_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=? AND presented_id=? ORDER BY round_no DESC LIMIT 2", org, id, division, attempt, pr.ID)
		if er != nil {
			return nil, er
		}
		for rr.Next() {
			var data []byte
			if er = rr.Scan(&data); er != nil {
				rr.Close()
				return nil, er
			}
			var rd Round
			if er = v2Unmarshal(data, &rd); er != nil {
				rr.Close()
				return nil, er
			}
			rd.Votes = map[int64]int{}
			rd.VoteTimes = map[int64]time.Time{}
			pr.Rounds = append(pr.Rounds, rd)
		}
		er = rr.Err()
		rr.Close()
		if er != nil {
			return nil, er
		}
		if len(pr.Rounds) == 2 {
			pr.Rounds[0], pr.Rounds[1] = pr.Rounds[1], pr.Rounds[0]
		}
		ids := []any{}
		for _, rd := range pr.Rounds {
			ids = append(ids, rd.ID)
		}
		if len(ids) > 0 {
			votes, er := v2Read(ctx, q, "exam_votes_v2", org, id, " AND division_id=? AND attempt_id=? AND presented_id=? AND round_id IN ("+v2Placeholders(len(ids))+")", append([]any{division, attempt, pr.ID}, ids...), "")
			if er != nil {
				return nil, er
			}
			for _, r := range votes {
				var v v2Vote
				if er = v2Unmarshal(r.Data, &v); er != nil {
					return nil, er
				}
				for i := range pr.Rounds {
					rd := &pr.Rounds[i]
					if rd.ID == r.num("round_id") {
						rd.Votes[r.num("account_id")] = v.Value
						if v.At != nil {
							rd.VoteTimes[r.num("account_id")] = *v.At
						}
					}
				}
			}
		}
		at.Presented = []Presented{pr}
	}
	// Only the sibling attempt's header is needed for current/retake indicators.
	others, err := v2Read(ctx, q, "exam_attempts_v2", org, id, " AND division_id=? AND student_account_id=? AND id<>?", []any{division, at.Student.AccountID, attempt}, "")
	if err != nil {
		return nil, err
	}
	for _, r := range others {
		var other Attempt
		if err = v2Unmarshal(r.Data, &other); err != nil {
			return nil, err
		}
		d.Attempts = append(d.Attempts, other)
	}
	return e, nil
}

func v2ReadProgress(ctx context.Context, q V2Querier, org, id, division, attempt int64, at *Attempt) error {
	rows, err := v2Read(ctx, q, "exam_attempt_part_progress_v2", org, id, " AND division_id=? AND attempt_id=?", []any{division, attempt}, "")
	if err != nil {
		return err
	}
	for _, r := range rows {
		var p v2Progress
		if err = v2Unmarshal(r.Data, &p); err != nil {
			return err
		}
		if p.Progress != nil {
			at.Progress[r.num("part_id")] = *p.Progress
		}
		if p.Cycle != nil {
			at.Cycles[r.num("part_id")] = *p.Cycle
		}
	}
	return nil
}
