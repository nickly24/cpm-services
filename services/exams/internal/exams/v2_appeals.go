package exams

import (
	"database/sql"
	"net/http"
	"strings"
)

func (s *Server) appealsPageV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64) bool {
	if r.Method != "GET" || op != "appeals" || strings.TrimSpace(p.Query["q"]) != "" {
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
	if !a.Can(false) {
		failure(w, Denied)
		return true
	}
	limit, offset, err := v2PageParams(p)
	if err != nil {
		failure(w, err)
		return true
	}
	e, err := v2ThinAttempt(r.Context(), tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, false)
	if err == nil {
		err = scope(e, a, p, false, false)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	args := []any{a.OrganizationID, id, p.DivisionID, p.AttemptID}
	filter := "organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?"
	var total int
	if err = tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM exam_appeals_v2 WHERE "+filter, args...).Scan(&total); err != nil {
		failure(w, err)
		return true
	}
	offset = min(offset, total)
	rr, err := tx.QueryContext(r.Context(), "SELECT data FROM exam_appeals_v2 WHERE "+filter+" ORDER BY position_no,id LIMIT ? OFFSET ?", append(args, limit, offset)...)
	if err != nil {
		failure(w, err)
		return true
	}
	defer rr.Close()
	items := []any{}
	for rr.Next() {
		var raw []byte
		var ap Appeal
		if err = rr.Scan(&raw); err == nil {
			err = v2Unmarshal(raw, &ap)
		}
		if err != nil {
			failure(w, err)
			return true
		}
		items = append(items, ap)
	}
	if err = rr.Err(); err != nil {
		failure(w, err)
		return true
	}
	respond(w, 200, v2PageResult(items, total, limit, offset))
	return true
}
