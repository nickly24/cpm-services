package exams

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) protocolPageV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64) bool {
	if r.Method != "GET" || !oneOf(op, "protocol", "rounds") || strings.TrimSpace(p.Query["q"]) != "" {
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
	tx, err := s.DB.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		failure(w, err)
		return true
	}
	defer tx.Rollback()
	e, err := v2ThinAttempt(r.Context(), tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, false)
	if err == nil {
		err = scope(e, a, p, false, false)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	d := e.Divisions[p.DivisionID]
	if d == nil {
		failure(w, Missing)
		return true
	}
	ix := attemptIndex(d, p.AttemptID)
	if ix < 0 || !canReadAttempt(&d.Attempts[ix], a, a.Can(false)) {
		failure(w, Missing)
		return true
	}
	at := &d.Attempts[ix]
	if at.DefinitionKey != "" {
		def, er := v2LoadDefinition(r.Context(), tx, a.OrganizationID, id, at.DefinitionKey, true, true)
		if er != nil {
			failure(w, er)
			return true
		}
		at.Parts = def.Parts
		v2RestoreAttemptConfig(at, def.Config)
	}
	progress, er := v2Read(r.Context(), tx, "exam_attempt_part_progress_v2", a.OrganizationID, id, " AND division_id=? AND attempt_id=?", []any{p.DivisionID, p.AttemptID}, "")
	if er != nil {
		failure(w, er)
		return true
	}
	for _, row := range progress {
		var v v2Progress
		if er = v2Unmarshal(row.Data, &v); er != nil {
			failure(w, er)
			return true
		}
		if v.Progress != nil {
			at.Progress[row.num("part_id")] = *v.Progress
		}
	}
	if op == "rounds" && a.Role == "student" {
		failure(w, Denied)
		return true
	}
	args := []any{a.OrganizationID, id, p.DivisionID, p.AttemptID}
	base := "organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?"
	table, order, anchorKey := "exam_presented_questions_v2", "sequence_no", "through_sequence_no"
	if op == "rounds" {
		table, order, anchorKey = "exam_rounds_v2", "round_no", "through_round_no"
		base += " AND presented_id=?"
		args = append(args, p.PresentedID)
	}
	var upper int
	if err = tx.QueryRowContext(r.Context(), "SELECT COALESCE(MAX("+order+"),0) FROM "+table+" WHERE "+base, args...).Scan(&upper); err != nil {
		failure(w, err)
		return true
	}
	if op == "rounds" && upper == 0 {
		failure(w, Missing)
		return true
	}
	anchor := upper
	if raw := p.Query[anchorKey]; raw != "" {
		n, er := strconv.Atoi(raw)
		if er != nil || n < 0 {
			failure(w, Bad("invalid_"+anchorKey))
			return true
		}
		anchor = min(anchor, n)
	}
	filter := base + " AND " + order + "<=?"
	fa := append(append([]any{}, args...), anchor)
	var total int
	if err = tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM "+table+" WHERE "+filter, fa...).Scan(&total); err != nil {
		failure(w, err)
		return true
	}
	offset = min(offset, total)
	query := "SELECT data FROM " + table + " WHERE " + filter + " ORDER BY " + order + " LIMIT ? OFFSET ?"
	pa := append(append([]any{}, fa...), limit, offset)
	rows, err := tx.QueryContext(r.Context(), query, pa...)
	if err != nil {
		failure(w, err)
		return true
	}
	ps := []Presented{}
	rs := []Round{}
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			rows.Close()
			failure(w, err)
			return true
		}
		if op == "protocol" {
			var q Presented
			if err = v2Unmarshal(raw, &q); err != nil {
				rows.Close()
				failure(w, err)
				return true
			}
			ps = append(ps, q)
		} else {
			var rd Round
			if err = v2Unmarshal(raw, &rd); err != nil {
				rows.Close()
				failure(w, err)
				return true
			}
			rd.Votes = map[int64]int{}
			rd.VoteTimes = map[int64]time.Time{}
			rs = append(rs, rd)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		failure(w, err)
		return true
	}
	roundMap := map[int64]*Round{}
	if op == "protocol" && len(ps) > 0 {
		pids := []any{}
		qids := []any{}
		pm := map[int64]*Presented{}
		for i := range ps {
			pids = append(pids, ps[i].ID)
			qids = append(qids, ps[i].Question.ID)
			pm[ps[i].ID] = &ps[i]
		}
		questions, er := v2Read(r.Context(), tx, "exam_definition_questions_v2", a.OrganizationID, id, " AND definition_key=? AND id IN ("+v2Placeholders(len(qids))+")", append([]any{at.DefinitionKey}, qids...), "")
		if er != nil {
			failure(w, er)
			return true
		}
		qm := map[int64]Question{}
		for _, raw := range questions {
			var q Question
			if er = v2Unmarshal(raw.Data, &q); er != nil {
				failure(w, er)
				return true
			}
			qm[q.ID] = q
		}
		for i := range ps {
			q, ok := qm[ps[i].Question.ID]
			if !ok {
				failure(w, &APIError{503, "storage_unavailable"})
				return true
			}
			ps[i].Question = q
		}
		rrs, er := v2Read(r.Context(), tx, "exam_rounds_v2", a.OrganizationID, id, " AND division_id=? AND attempt_id=? AND presented_id IN ("+v2Placeholders(len(pids))+")", append([]any{p.DivisionID, p.AttemptID}, pids...), "")
		if er != nil {
			failure(w, er)
			return true
		}
		for _, raw := range rrs {
			var rd Round
			if er = v2Unmarshal(raw.Data, &rd); er != nil {
				failure(w, er)
				return true
			}
			rd.Votes = map[int64]int{}
			rd.VoteTimes = map[int64]time.Time{}
			q := pm[raw.num("presented_id")]
			q.Rounds = append(q.Rounds, rd)
		}
		for i := range ps {
			for j := range ps[i].Rounds {
				roundMap[ps[i].Rounds[j].ID] = &ps[i].Rounds[j]
			}
		}
	} else {
		for i := range rs {
			roundMap[rs[i].ID] = &rs[i]
		}
	}
	if len(roundMap) > 0 {
		ids := []any{}
		for id := range roundMap {
			ids = append(ids, id)
		}
		votes, er := v2Read(r.Context(), tx, "exam_votes_v2", a.OrganizationID, id, " AND division_id=? AND attempt_id=? AND round_id IN ("+v2Placeholders(len(ids))+")", append([]any{p.DivisionID, p.AttemptID}, ids...), "")
		if er != nil {
			failure(w, er)
			return true
		}
		for _, raw := range votes {
			rd := roundMap[raw.num("round_id")]
			var v v2Vote
			if er = v2Unmarshal(raw.Data, &v); er != nil {
				failure(w, er)
				return true
			}
			rd.Votes[raw.num("account_id")] = v.Value
			if v.At != nil {
				rd.VoteTimes[raw.num("account_id")] = *v.At
			}
		}
	}
	items := []any{}
	if op == "protocol" {
		at.Presented = ps
		var current int64
		if err = tx.QueryRowContext(r.Context(), "SELECT id FROM exam_presented_questions_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=? ORDER BY sequence_no DESC LIMIT 1", a.OrganizationID, id, p.DivisionID, p.AttemptID).Scan(&current); err != nil && err != sql.ErrNoRows {
			failure(w, err)
			return true
		}
		if len(ps) == 0 || ps[len(ps)-1].ID != current {
			at.Presented = append(append([]Presented{}, ps...), Presented{ID: current})
		}
		for i := range ps {
			items = append(items, questionDTO(at, &ps[i], a, a.Can(false)))
		}
	} else {
		for i := range rs {
			items = append(items, roundDTO(&rs[i], a, len(at.Members), a.Can(false), at.Members))
		}
	}
	respond(w, 200, map[string]any{"items": items, "total": total, "limit": limit, "offset": offset, anchorKey: anchor})
	return true
}
