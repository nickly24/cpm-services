package exams

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

func v2PageParams(p Params) (limit, offset int, err error) {
	_, _, limit, err = pageWindow(0, p)
	if err != nil {
		return
	}
	if p.Query["offset"] != "" {
		offset, err = strconv.Atoi(p.Query["offset"])
	}
	return
}
func (s *Server) pageV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64) bool {
	if r.Method != "GET" || !oneOf(op, "questions", "assignments") {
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
	limit, offset, err := v2PageParams(p)
	if err != nil {
		failure(w, err)
		return true
	}
	e, err := v2Load(r.Context(), s.DB, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID, CountBank: op == "assignments" && p.Query["include_readiness"] == "true"})
	if err == nil {
		err = scope(e, a, p, false, false)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	if op == "questions" {
		if !a.Can(false) {
			failure(w, Denied)
			return true
		}
		if raw := p.Query["part_id"]; raw != "" {
			p.PartID, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || p.PartID < 1 {
				failure(w, Bad("invalid_part_id"))
				return true
			}
		}
		where := "q.organization_id=? AND q.exam_id=?"
		args := []any{a.OrganizationID, id}
		if p.PartID > 0 {
			where += " AND q.part_id=?"
			args = append(args, p.PartID)
		}
		if text := strings.ToLower(strings.TrimSpace(p.Query["q"])); text != "" {
			where += " AND (INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(q.data,'$.question_text'))),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(q.data,'$.answer_text'))),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(pt.data,'$.code'))),?)>0 OR INSTR(CAST(q.id AS CHAR),?)>0)"
			args = append(args, text, text, text, text)
		}
		from := " FROM exam_questions_v2 q JOIN exam_parts_v2 pt ON pt.organization_id=q.organization_id AND pt.exam_id=q.exam_id AND pt.id=q.part_id WHERE " + where
		var total int
		if err = s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*)"+from, args...).Scan(&total); err != nil {
			failure(w, err)
			return true
		}
		offset = min(offset, total)
		all := append(append([]any{}, args...), limit, offset)
		rows, er := s.DB.QueryContext(r.Context(), "SELECT q.data,JSON_UNQUOTE(JSON_EXTRACT(pt.data,'$.code'))"+from+" ORDER BY pt.position_no,q.position_no LIMIT ? OFFSET ?", all...)
		if er != nil {
			failure(w, er)
			return true
		}
		defer rows.Close()
		items := []any{}
		for rows.Next() {
			var raw []byte
			var code string
			if er = rows.Scan(&raw, &code); er != nil {
				failure(w, er)
				return true
			}
			var q Question
			if er = json.Unmarshal(raw, &q); er != nil {
				failure(w, er)
				return true
			}
			items = append(items, map[string]any{"id": q.ID, "part_id": q.PartID, "part_code": code, "question_text": q.Text, "answer_text": q.Answer, "revision": q.Revision})
		}
		if er = rows.Err(); er != nil {
			failure(w, er)
			return true
		}
		respond(w, 200, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset})
		return true
	}
	if a.Role != "examinator" && !a.Can(false) {
		failure(w, Denied)
		return true
	}
	if p.DivisionID < 1 || e.Divisions[p.DivisionID] == nil {
		failure(w, Missing)
		return true
	}
	where := "aa.organization_id=? AND aa.exam_id=? AND aa.division_id=?"
	args := []any{a.OrganizationID, id, p.DivisionID}
	if !a.Can(false) {
		where += " AND EXISTS(SELECT 1 FROM exam_assignment_members_v2 m WHERE m.organization_id=aa.organization_id AND m.exam_id=aa.exam_id AND m.division_id=aa.division_id AND m.assignment_id=aa.id AND m.account_id=?)"
		args = append(args, a.AccountID)
		var n int
		if er := s.DB.QueryRowContext(r.Context(), "SELECT 1 FROM exam_assignment_members_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND account_id=? LIMIT 1", a.OrganizationID, id, p.DivisionID, a.AccountID).Scan(&n); er != nil {
			if er == sql.ErrNoRows {
				er = Missing
			}
			failure(w, er)
			return true
		}
	}
	if p.StudentID > 0 {
		where += " AND aa.student_account_id=?"
		args = append(args, p.StudentID)
	}
	if status := p.Query["status"]; status != "" {
		where += " AND COALESCE(at.status,'not_started')=?"
		args = append(args, status)
	}
	if n := p.Query["attempt_no"]; n != "" {
		where += " AND aa.attempt_no=?"
		args = append(args, n)
	}
	if text := strings.ToLower(strings.TrimSpace(p.Query["q"])); text != "" {
		where += " AND (INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(aa.data,'$.student.full_name'))),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(aa.data,'$.student.login'))),?)>0 OR INSTR(CAST(aa.student_account_id AS CHAR),?)>0 OR INSTR(LOWER(JSON_UNQUOTE(JSON_EXTRACT(aa.data,'$.commission_name'))),?)>0)"
		args = append(args, text, text, text, text)
	}
	from := " FROM exam_assignments_v2 aa LEFT JOIN exam_attempts_v2 at ON at.organization_id=aa.organization_id AND at.exam_id=aa.exam_id AND at.division_id=aa.division_id AND at.assignment_id=aa.id AND at.history_generation=aa.history_generation WHERE " + where
	var total int
	if err = s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*)"+from, args...).Scan(&total); err != nil {
		failure(w, err)
		return true
	}
	offset = min(offset, total)
	ids := []int64{}
	all := append(append([]any{}, args...), limit, offset)
	rr, err := s.DB.QueryContext(r.Context(), "SELECT aa.id"+from+" ORDER BY aa.position_no,aa.id LIMIT ? OFFSET ?", all...)
	if err != nil {
		failure(w, err)
		return true
	}
	for rr.Next() {
		var id int64
		if err = rr.Scan(&id); err != nil {
			rr.Close()
			failure(w, err)
			return true
		}
		ids = append(ids, id)
	}
	err = rr.Err()
	rr.Close()
	if err != nil {
		failure(w, err)
		return true
	}
	if len(ids) == 0 {
		respond(w, 200, map[string]any{"items": []any{}, "total": total, "limit": limit, "offset": offset})
		return true
	}
	e, err = v2Load(r.Context(), s.DB, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID, AssignmentIDs: ids, Assignments: true, Attempts: true, Summary: true, CountBank: p.Query["include_readiness"] == "true"})
	if err != nil {
		failure(w, err)
		return true
	}
	if p.Query["include_readiness"] == "true" {
		members := []int64{}
		for _, as := range e.Divisions[p.DivisionID].Assignments {
			members = append(members, as.Student.AccountID)
			for _, m := range as.Members {
				members = append(members, m.AccountID)
			}
		}
		p.Members, err = s.readMembers(r, a, p, e.DirectionID, members)
		if err != nil {
			failure(w, err)
			return true
		}
	}
	pp := p
	pp.Query = map[string]string{}
	for k, v := range p.Query {
		pp.Query[k] = v
	}
	pp.Query["offset"] = "0"
	pp.Query["q"] = ""
	out, err := Query(e, a, op, pp)
	if err != nil {
		failure(w, err)
		return true
	}
	page := out.(map[string]any)
	page["total"] = total
	page["offset"] = offset
	respond(w, 200, page)
	return true
}
