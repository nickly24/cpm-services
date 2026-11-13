package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
)

func v2SchemaAvailable(ctx context.Context, q V2Querier, org int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM exam_storage_routes_v2 LIMIT 1").Scan(&n)
	if v2AbsentSchema(err) {
		_, err = v2LegacyFallback(ctx, q, org, 0)
		return false, err
	}
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	// Mixed legacy/V2 readers must also reject an orphan normalized snapshot,
	// otherwise NOT EXISTS(active route) would resurrect its archived document.
	err = q.QueryRowContext(ctx, `SELECT 1 FROM exam_headers_v2 h LEFT JOIN exam_storage_routes_v2 r ON r.organization_id=h.organization_id AND r.exam_id=h.exam_id WHERE h.organization_id=? AND r.exam_id IS NULL LIMIT 1`, org).Scan(&n)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, &APIError{503, "storage_route_missing"}
}

// A compact indexed projection. No question text, definition, protocol or votes.
func listV2Catalog(ctx context.Context, db V2Querier, a Actor, p Params) ([]catalogRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT h.data,
 (SELECT JSON_ARRAYAGG(p.division_id) FROM exam_placements_v2 p WHERE p.organization_id=h.organization_id AND p.exam_id=h.exam_id),
 (SELECT p.data FROM exam_placements_v2 p WHERE p.organization_id=h.organization_id AND p.exam_id=h.exam_id AND p.division_id=?),
 (SELECT COUNT(*) FROM exam_parts_v2 b WHERE b.organization_id=h.organization_id AND b.exam_id=h.exam_id),
 (SELECT COUNT(*) FROM exam_questions_v2 b WHERE b.organization_id=h.organization_id AND b.exam_id=h.exam_id),
 (SELECT COUNT(*) FROM exam_assignment_members_v2 m WHERE m.organization_id=h.organization_id AND m.exam_id=h.exam_id AND m.division_id=? AND m.account_id=?)
 FROM exam_headers_v2 h JOIN exam_storage_routes_v2 r ON r.organization_id=h.organization_id AND r.exam_id=h.exam_id AND r.active_storage='V2' WHERE h.organization_id=? ORDER BY h.exam_id`, p.DivisionID, p.DivisionID, a.AccountID, a.OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []catalogRecord{}
	for rows.Next() {
		var meta, ids, division []byte
		rec := catalogRecord{}
		if err = rows.Scan(&meta, &ids, &division, &rec.Parts, &rec.Questions, &rec.Assigned); err != nil {
			return nil, err
		}
		e := &Exam{}
		if err = v2Unmarshal(meta, e); err != nil {
			return nil, err
		}
		e.Divisions = map[int64]*Division{}
		var ds []int64
		if len(ids) > 0 {
			if err = json.Unmarshal(ids, &ds); err != nil {
				return nil, err
			}
		}
		for _, d := range ds {
			e.Divisions[d] = &Division{ID: d}
		}
		if len(division) > 0 {
			d := &Division{}
			if err = v2Unmarshal(division, d); err != nil {
				return nil, err
			}
			e.Divisions[d.ID] = d
		}
		rec.Exam = e
		out = append(out, rec)
	}
	return out, rows.Err()
}
func (s *Server) overviewV2(w http.ResponseWriter, r *http.Request, a Actor, p Params, id int64) bool {
	mode, err := V2ReadStorage(r.Context(), s.DB, a.OrganizationID, id)
	if err != nil {
		failure(w, err)
		return true
	}
	if mode != "V2" {
		return false
	}
	e, err := v2Load(r.Context(), s.DB, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID, CountBank: true})
	if err == nil {
		err = scope(e, a, p, false, false)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	detail, err := Query(e, a, "detail", p)
	if err != nil {
		failure(w, err)
		return true
	}
	counts := map[string]int{"parts": len(e.Parts), "questions": examQuestionCount(e)}
	for name, table := range map[string]string{"commissions": "exam_commissions_v2", "assignments": "exam_assignments_v2"} {
		var n int
		if err = s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM "+table+" WHERE organization_id=? AND exam_id=? AND division_id=?", a.OrganizationID, id, p.DivisionID).Scan(&n); err != nil {
			failure(w, err)
			return true
		}
		counts[name] = n
	}
	var pending, running, completed, results int
	err = s.DB.QueryRowContext(r.Context(), "SELECT COALESCE(SUM(status='pending_ready'),0),COALESCE(SUM(status='in_progress'),0),COALESCE(SUM(status='completed'),0),COUNT(DISTINCT CASE WHEN status='completed' THEN student_account_id END) FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND division_id=?", a.OrganizationID, id, p.DivisionID).Scan(&pending, &running, &completed, &results)
	if err != nil {
		failure(w, err)
		return true
	}
	counts["pending"] = pending
	counts["in_progress"] = running
	counts["completed"] = completed
	counts["results"] = results
	var average any
	if e.Kind == "outside_lms" {
		var n int
		var avg sql.NullFloat64
		err = s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*),AVG(CAST(JSON_UNQUOTE(JSON_EXTRACT(data,'$.grade')) AS DECIMAL(10,2))) FROM exam_outside_results_v2 WHERE organization_id=? AND exam_id=? AND division_id=?", a.OrganizationID, id, p.DivisionID).Scan(&n, &avg)
		if err != nil {
			failure(w, err)
			return true
		}
		counts["results"] = n
		if avg.Valid {
			average = avg.Float64
		}
	}
	respond(w, 200, map[string]any{"exam": detail, "counts": counts, "average_grade": average})
	return true
}
func v2TrainingCatalog(ctx context.Context, db V2Querier, org, division, direction int64) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `SELECT h.exam_id,h.name,p.data,(SELECT COUNT(*) FROM exam_parts_v2 pt WHERE pt.organization_id=h.organization_id AND pt.exam_id=h.exam_id) FROM exam_headers_v2 h JOIN exam_storage_routes_v2 r ON r.organization_id=h.organization_id AND r.exam_id=h.exam_id AND r.active_storage='V2' JOIN exam_placements_v2 p ON p.organization_id=h.organization_id AND p.exam_id=h.exam_id AND p.division_id=? WHERE h.organization_id=? AND h.direction_id=? AND h.exam_type='classic' AND JSON_EXTRACT(p.data,'$.training_enabled')=true AND EXISTS(SELECT 1 FROM exam_questions_v2 q JOIN exam_parts_v2 pt ON pt.organization_id=q.organization_id AND pt.exam_id=q.exam_id AND pt.id=q.part_id WHERE q.organization_id=h.organization_id AND q.exam_id=h.exam_id AND TRIM(JSON_UNQUOTE(JSON_EXTRACT(q.data,'$.question_text')))<>'' AND TRIM(JSON_UNQUOTE(JSON_EXTRACT(q.data,'$.answer_text')))<>'') ORDER BY h.exam_id LIMIT 1001`, division, org, direction)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var name string
		var raw []byte
		var parts int
		if err = rows.Scan(&id, &name, &raw, &parts); err != nil {
			return nil, err
		}
		var d Division
		if err = v2Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"kind": "exam", "refId": strconv.FormatInt(id, 10), "exam_id": id, "name": name, "direction_id": direction, "parts_count": parts, "start_at": d.Config.StartAt, "end_at": d.Config.EndAt})
	}
	return out, rows.Err()
}
