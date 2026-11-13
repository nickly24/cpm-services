package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// List endpoints select their page in SQL, then hydrate only its small summaries.
// They never read question snapshots, presented questions, rounds or vote history.
func (s *Server) adminPageV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64) bool {
	if r.Method != http.MethodGet || !oneOf(op, "commissions", "attempts", "results") {
		return false
	}
	mode, err := V2ReadStorage(r.Context(), s.DB, a.OrganizationID, id)
	if err != nil {
		failure(w, err)
		return true
	}
	if mode != "V2" {
		return false
	}
	tx, err := s.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		failure(w, err)
		return true
	}
	defer tx.Rollback()
	out, err := v2AdminPage(r.Context(), tx, op, a, p, id)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		failure(w, err)
	} else {
		respond(w, http.StatusOK, out)
	}
	return true
}

func v2AdminPage(ctx context.Context, q V2Querier, op string, a Actor, p Params, id int64) (any, error) {
	limit, offset, err := v2PageParams(p)
	if err != nil {
		return nil, err
	}
	e, err := v2Load(ctx, q, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID})
	if err != nil {
		return nil, err
	}
	if err = scope(e, a, p, false, false); err != nil {
		return nil, err
	}
	d := e.Divisions[p.DivisionID]
	if d == nil {
		return nil, Missing
	}
	if !a.Can(false) && a.Role != "examinator" && a.Role != "student" {
		return nil, Denied
	}
	if a.Role == "examinator" {
		var n int
		err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM exam_assignment_members_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND account_id=?) OR EXISTS(SELECT 1 FROM exam_attempt_members_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND account_id=?)`, a.OrganizationID, id, p.DivisionID, a.AccountID, a.OrganizationID, id, p.DivisionID, a.AccountID).Scan(&n)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, Missing
		}
	}
	if op == "commissions" && !a.Can(false) || op == "attempts" && a.Role == "student" {
		return nil, Denied
	}
	if op == "results" {
		filter, er := ParseExamDateFilter(p.Query)
		if er != nil {
			return nil, er
		}
		if !filter.Match(e, p.DivisionID) {
			return v2PageResult([]any{}, 0, limit, 0), nil
		}
	}
	switch op {
	case "commissions":
		return v2CommissionPage(ctx, q, e, d, p, limit, offset)
	case "attempts":
		return v2AttemptPage(ctx, q, e, d, a, p, limit, offset)
	case "results":
		if e.Kind == "outside_lms" {
			return v2OutsidePage(ctx, q, e, d, a, p, limit, offset)
		}
		return v2ResultsPage(ctx, q, e, d, a, p, limit, offset)
	}
	return nil, Missing
}

func v2PageResult(items []any, total, limit, offset int) map[string]any {
	return map[string]any{"items": items, "total": total, "limit": limit, "offset": min(offset, total)}
}
func v2ListScope(alias string) string {
	return alias + ".organization_id=? AND " + alias + ".exam_id=? AND " + alias + ".division_id=?"
}
func v2ListArgs(e *Exam, d *Division) []any { return []any{e.OrganizationID, e.ID, d.ID} }
func v2SearchStudent(alias string, p Params, where *string, args *[]any) {
	if term := strings.ToLower(strings.TrimSpace(p.Query["q"])); term != "" {
		*where += " AND (INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(" + alias + ".data,'$.student.full_name'))),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(" + alias + ".data,'$.student.login'))),?)>0 OR INSTR(CAST(" + alias + ".student_account_id AS CHAR),?)>0)"
		*args = append(*args, term, term, term)
	}
}
func v2SelectIDs(ctx context.Context, q V2Querier, prefix, from, field, order string, args []any, limit, offset int) ([]int64, int, error) {
	var total int
	if err := q.QueryRowContext(ctx, prefix+"SELECT COUNT(*) "+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.QueryContext(ctx, prefix+"SELECT "+field+" "+from+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(append([]any{}, args...), limit, min(offset, total))...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		ids = append(ids, id)
	}
	return ids, total, rows.Err()
}
func v2IDArgs(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func v2CommissionPage(ctx context.Context, q V2Querier, e *Exam, d *Division, p Params, limit, offset int) (any, error) {
	where, args := v2ListScope("c"), v2ListArgs(e, d)
	if term := strings.ToLower(strings.TrimSpace(p.Query["q"])); term != "" {
		where += ` AND (INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(c.data,'$.name'))),?)>0 OR INSTR(CAST(c.id AS CHAR),?)>0 OR EXISTS(SELECT 1 FROM exam_commission_members_v2 m WHERE m.organization_id=c.organization_id AND m.exam_id=c.exam_id AND m.division_id=c.division_id AND m.commission_id=c.id AND (INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(m.data,'$.full_name'))),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(m.data,'$.login'))),?)>0 OR INSTR(CAST(m.account_id AS CHAR),?)>0)))`
		args = append(args, term, term, term, term, term)
	}
	ids, total, err := v2SelectIDs(ctx, q, "", "FROM exam_commissions_v2 c WHERE "+where, "c.id", "c.position_no,c.id", args, limit, offset)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if len(ids) == 0 {
		return v2PageResult(items, total, limit, offset), nil
	}
	suffix := " AND division_id=? AND id IN (" + v2Placeholders(len(ids)) + ")"
	rr, err := v2Read(ctx, q, "exam_commissions_v2", e.OrganizationID, e.ID, suffix, append([]any{d.ID}, v2IDArgs(ids)...), "")
	if err != nil {
		return nil, err
	}
	commissions := map[int64]*Commission{}
	for _, r := range rr {
		var c Commission
		if err = v2Unmarshal(r.Data, &c); err != nil {
			return nil, err
		}
		c.Members = []Member{}
		commissions[c.ID] = &c
	}
	rr, err = v2Read(ctx, q, "exam_commission_members_v2", e.OrganizationID, e.ID, " AND division_id=? AND commission_id IN ("+v2Placeholders(len(ids))+")", append([]any{d.ID}, v2IDArgs(ids)...), "")
	if err != nil {
		return nil, err
	}
	for _, r := range rr {
		var m Member
		if err = v2Unmarshal(r.Data, &m); err != nil {
			return nil, err
		}
		c := commissions[r.num("commission_id")]
		c.Members = append(c.Members, m)
	}
	counts := map[int64]int{}
	countRows, err := q.QueryContext(ctx, `SELECT CAST(JSON_UNQUOTE(JSON_EXTRACT(data,'$.commission_id')) AS SIGNED),COUNT(*) FROM exam_assignments_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND CAST(JSON_UNQUOTE(JSON_EXTRACT(data,'$.commission_id')) AS SIGNED) IN (`+v2Placeholders(len(ids))+`) GROUP BY CAST(JSON_UNQUOTE(JSON_EXTRACT(data,'$.commission_id')) AS SIGNED)`, append(v2ListArgs(e, d), v2IDArgs(ids)...)...)
	if err != nil {
		return nil, err
	}
	for countRows.Next() {
		var id int64
		var n int
		if err = countRows.Scan(&id, &n); err != nil {
			countRows.Close()
			return nil, err
		}
		counts[id] = n
	}
	err = countRows.Err()
	countRows.Close()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		c := commissions[id]
		items = append(items, map[string]any{"id": c.ID, "name": c.Name, "members": c.Members, "revision": c.Revision, "assigned_students_count": counts[id]})
	}
	return v2PageResult(items, total, limit, offset), nil
}

func v2AttemptPage(ctx context.Context, q V2Querier, e *Exam, d *Division, a Actor, p Params, limit, offset int) (any, error) {
	where, args := v2ListScope("at"), v2ListArgs(e, d)
	if !a.Can(false) {
		where += ` AND EXISTS(SELECT 1 FROM exam_attempt_members_v2 m WHERE m.organization_id=at.organization_id AND m.exam_id=at.exam_id AND m.division_id=at.division_id AND m.attempt_id=at.id AND m.account_id=?)`
		args = append(args, a.AccountID)
	}
	if p.StudentID > 0 {
		where += " AND at.student_account_id=?"
		args = append(args, p.StudentID)
	}
	for _, key := range []string{"status", "attempt_no"} {
		if value := p.Query[key]; value != "" {
			where += " AND JSON_UNQUOTE(JSON_EXTRACT(at.data,'$." + key + "'))=?"
			args = append(args, value)
		}
	}
	v2SearchStudent("at", p, &where, &args)
	ids, total, err := v2SelectIDs(ctx, q, "", "FROM exam_attempts_v2 at WHERE "+where, "at.id", "at.position_no,at.id", args, limit, offset)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if len(ids) == 0 {
		return v2PageResult(items, total, limit, offset), nil
	}
	// Include each visible student's first/retake summaries so is_current_attempt
	// and retake status do not depend on which page contains the other attempt.
	students, err := v2Read(ctx, q, "exam_attempts_v2", e.OrganizationID, e.ID,
		" AND division_id=? AND id IN ("+v2Placeholders(len(ids))+")", append([]any{d.ID}, v2IDArgs(ids)...), "JSON_OBJECT('student_account_id',student_account_id)")
	if err != nil {
		return nil, err
	}
	studentIDs := []int64{}
	for _, row := range students {
		var v struct {
			ID int64 `json:"student_account_id"`
		}
		if err = v2Unmarshal(row.Data, &v); err != nil {
			return nil, err
		}
		studentIDs = append(studentIDs, v.ID)
	}
	allIDs, err := v2LoadListAssignments(ctx, q, e, d, studentIDs)
	if err != nil {
		return nil, err
	}
	counts, err := v2LoadListAttempts(ctx, q, e, d, allIDs)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*Attempt{}
	for i := range d.Attempts {
		byID[d.Attempts[i].ID] = &d.Attempts[i]
	}
	for _, id := range ids {
		at := byID[id]
		row := attemptDTO(e, d, at, a, p)
		delete(row, "current_question")
		if result, ok := row["result"].(map[string]any); ok {
			v2TrimListResult(result, counts[at.ID])
		}
		items = append(items, row)
	}
	return v2PageResult(items, total, limit, offset), nil
}

func v2OutsidePage(ctx context.Context, q V2Querier, e *Exam, d *Division, a Actor, p Params, limit, offset int) (any, error) {
	where, args := v2ListScope("o"), v2ListArgs(e, d)
	if a.Role == "student" {
		where += " AND o.student_account_id=?"
		args = append(args, a.AccountID)
	}
	if p.StudentID > 0 {
		where += " AND o.student_account_id=?"
		args = append(args, p.StudentID)
	}
	if grade := p.Query["grade"]; grade != "" {
		where += " AND JSON_UNQUOTE(JSON_EXTRACT(o.data,'$.grade'))=?"
		args = append(args, grade)
	}
	v2SearchStudent("o", p, &where, &args)
	order := "o.id"
	switch p.Query["sort"] {
	case "grade_desc":
		order = "CAST(JSON_UNQUOTE(JSON_EXTRACT(o.data,'$.grade')) AS SIGNED) DESC,o.position_no,o.id"
	case "points_desc":
		order = "CAST(JSON_UNQUOTE(JSON_EXTRACT(o.data,'$.points')) AS DECIMAL(65,20)) DESC,o.position_no,o.id"
	case "updated_desc":
		order = "CAST(JSON_UNQUOTE(JSON_EXTRACT(o.data,'$.revision')) AS SIGNED) DESC,o.position_no,o.id"
	case "created_desc":
		order = "o.id DESC"
	case "name_asc":
		order = "LOWER(JSON_UNQUOTE(JSON_EXTRACT(o.data,'$.student.full_name'))) COLLATE utf8mb4_bin,o.position_no,o.id"
	}
	ids, total, err := v2SelectIDs(ctx, q, "", "FROM exam_outside_results_v2 o WHERE "+where, "o.id", order, args, limit, offset)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if len(ids) == 0 {
		return v2PageResult(items, total, limit, offset), nil
	}
	rr, err := v2Read(ctx, q, "exam_outside_results_v2", e.OrganizationID, e.ID, " AND division_id=? AND id IN ("+v2Placeholders(len(ids))+")", append([]any{d.ID}, v2IDArgs(ids)...), "")
	if err != nil {
		return nil, err
	}
	byID := map[int64]OutsideResult{}
	for _, r := range rr {
		var v OutsideResult
		if err = v2Unmarshal(r.Data, &v); err != nil {
			return nil, err
		}
		byID[v.ID] = v
	}
	for _, id := range ids {
		items = append(items, outsideDTO(e, d, byID[id], a))
	}
	return v2PageResult(items, total, limit, offset), nil
}

func v2ResultsPage(ctx context.Context, q V2Querier, e *Exam, d *Division, a Actor, p Params, limit, offset int) (any, error) {
	aw, aa := v2ListScope("aa"), v2ListArgs(e, d)
	if a.Role == "student" {
		aw += " AND aa.student_account_id=?"
		aa = append(aa, a.AccountID)
	}
	if !a.Can(false) && a.Role == "examinator" {
		aw += ` AND EXISTS(SELECT 1 FROM exam_assignment_members_v2 m WHERE m.organization_id=aa.organization_id AND m.exam_id=aa.exam_id AND m.division_id=aa.division_id AND m.assignment_id=aa.id AND m.account_id=?)`
		aa = append(aa, a.AccountID)
	}
	if p.StudentID > 0 {
		aw += " AND aa.student_account_id=?"
		aa = append(aa, p.StudentID)
	}
	prefix := `WITH assigned AS (SELECT aa.*,ROW_NUMBER() OVER(PARTITION BY aa.student_account_id ORDER BY aa.position_no DESC,aa.id DESC) rn FROM exam_assignments_v2 aa WHERE ` + aw + `), latest AS (SELECT at.*,ROW_NUMBER() OVER(PARTITION BY at.student_account_id ORDER BY CAST(JSON_UNQUOTE(JSON_EXTRACT(at.data,'$.attempt_no')) AS SIGNED) DESC,at.id DESC) rn FROM exam_attempts_v2 at WHERE ` + v2ListScope("at") + ` AND at.status='completed') `
	args := append(aa, v2ListArgs(e, d)...)
	where := "aa.rn=1"
	if p.Query["completed_only"] == "true" || !a.Can(false) {
		where += " AND at.id IS NOT NULL"
	}
	if !a.Can(false) && a.Role == "examinator" {
		where += ` AND EXISTS(SELECT 1 FROM exam_attempt_members_v2 m WHERE m.organization_id=at.organization_id AND m.exam_id=at.exam_id AND m.division_id=at.division_id AND m.attempt_id=at.id AND m.account_id=?)`
		args = append(args, a.AccountID)
	}
	v2SearchStudent("aa", p, &where, &args)
	appeal := `SELECT ap.data FROM exam_appeals_v2 ap WHERE ap.organization_id=at.organization_id AND ap.exam_id=at.exam_id AND ap.division_id=at.division_id AND ap.attempt_id=at.id ORDER BY ap.position_no DESC,ap.id DESC LIMIT 1`
	if grade := p.Query["grade"]; grade != "" {
		where += ` AND at.id IS NOT NULL AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT((` + appeal + `),'$.new_grade')),JSON_UNQUOTE(JSON_EXTRACT(res.data,'$.calculated_grade')))=?`
		args = append(args, grade)
	}
	if has := p.Query["has_appeal"]; has != "" {
		where += ` AND at.id IS NOT NULL AND IF(EXISTS(SELECT 1 FROM exam_appeals_v2 ap WHERE ap.organization_id=at.organization_id AND ap.exam_id=at.exam_id AND ap.division_id=at.division_id AND ap.attempt_id=at.id),'true','false')=?`
		args = append(args, has)
	}
	from := `FROM assigned aa LEFT JOIN latest at ON at.student_account_id=aa.student_account_id AND at.rn=1 LEFT JOIN exam_attempt_results_v2 res ON res.organization_id=at.organization_id AND res.exam_id=at.exam_id AND res.division_id=at.division_id AND res.attempt_id=at.id WHERE ` + where
	students, total, err := v2SelectIDs(ctx, q, prefix, from, "aa.student_account_id", "aa.student_account_id", args, limit, offset)
	if err != nil {
		return nil, err
	}
	items := []any{}
	if len(students) == 0 {
		return v2PageResult(items, total, limit, offset), nil
	}
	ids, err := v2LoadListAssignments(ctx, q, e, d, students)
	if err != nil {
		return nil, err
	}
	counts, err := v2LoadListAttempts(ctx, q, e, d, ids)
	if err != nil {
		return nil, err
	}
	for _, student := range students {
		at := effectiveAttempt(d, student)
		if at == nil {
			var person Member
			for _, as := range d.Assignments {
				if as.Student.AccountID == student {
					person = as.Student
				}
			}
			items = append(items, map[string]any{"student": person, "result": nil, "status": "not_completed", "exam_date": examDateValue(e, d.ID)})
			continue
		}
		row := resultDTO(e, d, at, a)
		v2TrimListResult(row, counts[at.ID])
		if a.Can(false) {
			var first int64
			for _, old := range d.Attempts {
				if old.Student.AccountID == student && old.AttemptNo == 1 {
					first = old.ID
				}
			}
			row["first_attempt_id"] = first
			row["retake_assignment_id"] = nil
			for _, as := range d.Assignments {
				if as.Student.AccountID == student && as.AttemptNo == 2 {
					row["retake_assignment_id"] = as.ID
				}
			}
		}
		items = append(items, row)
	}
	return v2PageResult(items, total, limit, offset), nil
}

func v2LoadListAssignments(ctx context.Context, q V2Querier, e *Exam, d *Division, students []int64) ([]int64, error) {
	suffix := " AND division_id=? AND student_account_id IN (" + v2Placeholders(len(students)) + ")"
	selected := append([]any{d.ID}, v2IDArgs(students)...)
	rr, err := v2Read(ctx, q, "exam_assignments_v2", e.OrganizationID, e.ID, suffix, selected, "")
	if err != nil {
		return nil, err
	}
	for _, r := range rr {
		var as Assignment
		if err = v2Unmarshal(r.Data, &as); err != nil {
			return nil, err
		}
		d.Assignments = append(d.Assignments, as)
	}
	privileges, err := v2Read(ctx, q, "exam_privileges_v2", e.OrganizationID, e.ID, suffix, selected, "")
	if err != nil {
		return nil, err
	}
	for _, r := range privileges {
		var privilege Privilege
		if err = v2Unmarshal(r.Data, &privilege); err != nil {
			return nil, err
		}
		d.Privileges[r.num("student_account_id")] = privilege
	}
	rows, err := q.QueryContext(ctx, "SELECT id FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=?"+suffix+" ORDER BY position_no,id", append([]any{e.OrganizationID, e.ID}, selected...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func v2TrimListResult(row map[string]any, count int) {
	delete(row, "appeals")
	row["question_count"] = count
}

// Only metadata for selected attempts is materialized. The latest appeal is
// sufficient to calculate effective_grade; history has its own paged endpoint.
func v2LoadListAttempts(ctx context.Context, q V2Querier, e *Exam, d *Division, ids []int64) (map[int64]int, error) {
	counts := map[int64]int{}
	if len(ids) == 0 {
		return counts, nil
	}
	args := append([]any{d.ID}, v2IDArgs(ids)...)
	suffix := " AND division_id=? AND id IN (" + v2Placeholders(len(ids)) + ")"
	rr, err := v2Read(ctx, q, "exam_attempts_v2", e.OrganizationID, e.ID, suffix, args, "")
	if err != nil {
		return nil, err
	}
	byID := map[int64]*Attempt{}
	for _, r := range rr {
		var at Attempt
		if err = v2Unmarshal(r.Data, &at); err != nil {
			return nil, err
		}
		if r.OVStatus.Valid {
			v := r.OVStatus.String
			at.OVStatus = &v
		}
		if r.OVComment.Valid {
			v := r.OVComment.String
			at.OVComment = &v
		}
		at.OVRevision = r.OVRevision
		at.Ready = map[int64]bool{}
		at.ReadyAt = map[int64]time.Time{}
		at.Progress = map[int64]int{}
		at.Cycles = map[int64]int{}
		d.Attempts = append(d.Attempts, at)
	}
	for i := range d.Attempts {
		byID[d.Attempts[i].ID] = &d.Attempts[i]
	}
	suffix = " AND division_id=? AND attempt_id IN (" + v2Placeholders(len(ids)) + ")"
	for _, table := range []string{"exam_attempt_members_v2", "exam_attempt_part_progress_v2", "exam_attempt_results_v2"} {
		rr, err = v2Read(ctx, q, table, e.OrganizationID, e.ID, suffix, args, "")
		if err != nil {
			return nil, err
		}
		for _, r := range rr {
			at := byID[r.num("attempt_id")]
			switch table {
			case "exam_attempt_members_v2":
				var m v2ReadyMember
				if err = v2Unmarshal(r.Data, &m); err != nil {
					return nil, err
				}
				at.Members = append(at.Members, m.Member)
				if m.ReadySet {
					at.Ready[m.Member.AccountID] = m.Ready
				}
				if m.ReadyAt != nil {
					at.ReadyAt[m.Member.AccountID] = *m.ReadyAt
				}
			case "exam_attempt_part_progress_v2":
				var v v2Progress
				if err = v2Unmarshal(r.Data, &v); err != nil {
					return nil, err
				}
				if v.Progress != nil {
					at.Progress[r.num("part_id")] = *v.Progress
				}
				if v.Cycle != nil {
					at.Cycles[r.num("part_id")] = *v.Cycle
				}
			case "exam_attempt_results_v2":
				var v Attempt
				if err = v2Unmarshal(r.Data, &v); err != nil {
					return nil, err
				}
				at.RawHalf = v.RawHalf
				at.RoundedTotal = v.RoundedTotal
				at.MaxScore = v.MaxScore
				at.CalculatedGrade = v.CalculatedGrade
				at.Resolution = v.Resolution
			}
		}
	}
	defs := map[string]immutableDefinition{}
	for _, id := range ids {
		at := byID[id]
		if at == nil {
			continue
		}
		if at.DefinitionKey != "" {
			def, ok := defs[at.DefinitionKey]
			if !ok {
				def, err = v2LoadDefinition(ctx, q, e.OrganizationID, e.ID, at.DefinitionKey, true, true)
				if err != nil {
					return nil, err
				}
				defs[at.DefinitionKey] = def
			}
			v2RestoreAttemptConfig(at, def.Config)
			at.Parts = def.Parts
		}
	}
	metadata, err := q.QueryContext(ctx, `SELECT at.id,(SELECT ap.data FROM exam_appeals_v2 ap WHERE ap.organization_id=at.organization_id AND ap.exam_id=at.exam_id AND ap.division_id=at.division_id AND ap.attempt_id=at.id ORDER BY ap.position_no DESC,ap.id DESC LIMIT 1),(SELECT COUNT(*) FROM exam_presented_questions_v2 pq WHERE pq.organization_id=at.organization_id AND pq.exam_id=at.exam_id AND pq.division_id=at.division_id AND pq.attempt_id=at.id) FROM exam_attempts_v2 at WHERE `+v2ListScope("at")+` AND at.id IN (`+v2Placeholders(len(ids))+`)`, append(v2ListArgs(e, d), v2IDArgs(ids)...)...)
	if err != nil {
		return nil, err
	}
	defer metadata.Close()
	for metadata.Next() {
		var id int64
		var raw []byte
		var n int
		if err = metadata.Scan(&id, &raw, &n); err != nil {
			return nil, err
		}
		counts[id] = n
		if len(raw) > 0 {
			var ap Appeal
			if err = json.Unmarshal(raw, &ap); err != nil {
				return nil, err
			}
			byID[id].Appeals = []Appeal{ap}
		}
	}
	if err = metadata.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}
