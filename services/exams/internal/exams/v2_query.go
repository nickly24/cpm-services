package exams

import (
	"database/sql"
	"net/http"
)

// Basic screen metadata and one student's result must never hydrate the bank
// texts, other pupils or their protocols. CountBank is a grouped SQL count.
func (s *Server) simpleQueryV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64) bool {
	if r.Method != "GET" || !oneOf(op, "detail", "config", "parts", "readiness", "result") {
		return false
	}
	tx, err := s.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		failure(w, err)
		return true
	}
	defer tx.Rollback()
	mode, err := V2ReadStorage(r.Context(), tx, a.OrganizationID, id)
	if err != nil {
		failure(w, err)
		return true
	}
	if mode != "V2" {
		return false
	}
	if p.DivisionID < 1 {
		failure(w, Bad("division_context_required"))
		return true
	}
	profile := v2LoadProfile{Division: p.DivisionID, CountBank: true, Summary: true, LatestAppeal: !a.Can(false) || op != "result"}
	if op == "readiness" && p.AssignmentID > 0 {
		profile.Assignment = p.AssignmentID
		profile.Assignments = true
		profile.Attempts = true
	}
	if op == "result" {
		profile.Student = p.StudentID
		if a.Role == "student" {
			if p.StudentID != 0 && p.StudentID != a.AccountID {
				failure(w, Missing)
				return true
			}
			profile.Student = a.AccountID
		}
		if profile.Student < 1 {
			failure(w, Bad("student_account_id_required"))
			return true
		}
		profile.Assignments = true
		profile.Attempts = true
	}
	// Query's examiner visibility policy uses a real member row. Fetch just one
	// assigned student's metadata for the exam overview (no synthetic permissions).
	if op == "detail" && a.Role == "examinator" && !a.Can(false) {
		err = tx.QueryRowContext(r.Context(), `SELECT student_account_id FROM (
   SELECT aa.student_account_id FROM exam_assignments_v2 aa JOIN exam_assignment_members_v2 m ON m.organization_id=aa.organization_id AND m.exam_id=aa.exam_id AND m.division_id=aa.division_id AND m.assignment_id=aa.id WHERE aa.organization_id=? AND aa.exam_id=? AND aa.division_id=? AND m.account_id=?
   UNION ALL SELECT at.student_account_id FROM exam_attempts_v2 at JOIN exam_attempt_members_v2 m ON m.organization_id=at.organization_id AND m.exam_id=at.exam_id AND m.division_id=at.division_id AND m.attempt_id=at.id WHERE at.organization_id=? AND at.exam_id=? AND at.division_id=? AND m.account_id=?
  ) own LIMIT 1`, a.OrganizationID, id, p.DivisionID, a.AccountID, a.OrganizationID, id, p.DivisionID, a.AccountID).Scan(&profile.Student)
		if err == sql.ErrNoRows {
			err = Missing
		}
		if err != nil {
			failure(w, err)
			return true
		}
		profile.Assignments = true
		profile.Attempts = true
	}
	e, err := v2Load(r.Context(), tx, a.OrganizationID, id, profile)
	if err == nil {
		err = operationScope(e, a, p, op, false)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	d := e.Divisions[p.DivisionID]
	if op == "result" && d != nil {
		if e.Kind == "outside_lms" {
			rr, er := v2Read(r.Context(), tx, "exam_outside_results_v2", a.OrganizationID, id, " AND division_id=? AND student_account_id=?", []any{p.DivisionID, profile.Student}, "")
			if er != nil {
				failure(w, er)
				return true
			}
			for _, row := range rr {
				var v OutsideResult
				if er = v2Unmarshal(row.Data, &v); er != nil {
					failure(w, er)
					return true
				}
				d.Outside = append(d.Outside, v)
			}
		}
		for i := range d.Attempts {
			at := &d.Attempts[i]
			var n int
			if err = tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM exam_presented_questions_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?", a.OrganizationID, id, d.ID, at.ID).Scan(&n); err != nil {
				failure(w, err)
				return true
			}
			at.ProjectedQuestionCount = &n
		}
	}
	// Remote Core validation is deliberately outside the read transaction.
	if err = tx.Commit(); err != nil {
		failure(w, err)
		return true
	}
	if needsReferences(op) {
		members, er := s.Deps.References(r, a.OrganizationID, []int64{p.DivisionID}, e.DirectionID, uniqueIDs(operationMemberIDs(e, op, p, nil)))
		if er != nil {
			failure(w, er)
			return true
		}
		p.Members = scopeMembers(members, p.DivisionID)
	}
	out, err := Query(e, a, op, p)
	if err != nil {
		failure(w, err)
	} else {
		respond(w, 200, out)
	}
	return true
}
