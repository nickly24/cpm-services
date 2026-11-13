package exams

import (
	"context"
	"encoding/json"
	"fmt"
)

type v2StudentResult struct {
	Exam   *Exam
	Result map[string]any
}

// Read only the signed-in student's scalar results and <=6 commission members.
// No bank, presentation text, round or vote is materialized.
func v2StudentResults(ctx context.Context, tx V2Querier, a Actor, p Params) ([]v2StudentResult, error) {
	rows, err := tx.QueryContext(ctx, `SELECT h.data,p.data,t.data,d.data,r.data,
 (SELECT JSON_ARRAYAGG(JSON_EXTRACT(m.data,'$.member')) FROM exam_attempt_members_v2 m WHERE m.organization_id=t.organization_id AND m.exam_id=t.exam_id AND m.division_id=t.division_id AND m.attempt_id=t.id),
 (SELECT ap.data FROM exam_appeals_v2 ap WHERE ap.organization_id=t.organization_id AND ap.exam_id=t.exam_id AND ap.division_id=t.division_id AND ap.attempt_id=t.id ORDER BY ap.position_no DESC LIMIT 1),
 (SELECT COUNT(*) FROM exam_presented_questions_v2 q WHERE q.organization_id=t.organization_id AND q.exam_id=t.exam_id AND q.division_id=t.division_id AND q.attempt_id=t.id)
 FROM exam_attempts_v2 t JOIN exam_headers_v2 h ON h.organization_id=t.organization_id AND h.exam_id=t.exam_id JOIN exam_storage_routes_v2 sr ON sr.organization_id=h.organization_id AND sr.exam_id=h.exam_id AND sr.active_storage='V2' JOIN exam_placements_v2 p ON p.organization_id=t.organization_id AND p.exam_id=t.exam_id AND p.division_id=t.division_id LEFT JOIN exam_definitions_v2 d ON d.organization_id=t.organization_id AND d.exam_id=t.exam_id AND d.definition_key=t.definition_key JOIN exam_attempt_results_v2 r ON r.organization_id=t.organization_id AND r.exam_id=t.exam_id AND r.division_id=t.division_id AND r.attempt_id=t.id WHERE t.organization_id=? AND t.division_id=? AND t.student_account_id=? ORDER BY t.exam_id,t.position_no`, a.OrganizationID, p.DivisionID, a.AccountID)
	if err != nil {
		return nil, err
	}
	exams := map[int64]*Exam{}
	counts := map[int64]int{}
	order := []int64{}
	for rows.Next() {
		var h, pl, at, config, result, members, appeal []byte
		var n int
		if err = rows.Scan(&h, &pl, &at, &config, &result, &members, &appeal, &n); err != nil {
			rows.Close()
			return nil, err
		}
		e := &Exam{}
		d := &Division{}
		v := Attempt{}
		rv := v2Result{}
		if err = v2Unmarshal(h, e); err != nil {
			rows.Close()
			return nil, err
		}
		if existing := exams[e.ID]; existing != nil {
			e = existing
			d = e.Divisions[p.DivisionID]
		} else {
			if err = v2Unmarshal(pl, d); err != nil {
				rows.Close()
				return nil, err
			}
			e.Divisions = map[int64]*Division{d.ID: d}
			exams[e.ID] = e
			order = append(order, e.ID)
		}
		if err = v2Unmarshal(at, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if len(config) > 0 {
			var old Config
			if err = v2Unmarshal(config, &old); err != nil {
				rows.Close()
				return nil, err
			}
			v2RestoreAttemptConfig(&v, old)
		}
		if err = v2Unmarshal(result, &rv); err != nil {
			rows.Close()
			return nil, err
		}
		v.RawHalf = rv.RawHalf
		v.RoundedTotal = rv.RoundedTotal
		v.MaxScore = rv.MaxScore
		v.CalculatedGrade = rv.CalculatedGrade
		v.Resolution = rv.Resolution
		if len(members) > 0 {
			if err = json.Unmarshal(members, &v.Members); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if len(appeal) > 0 {
			var ap Appeal
			if err = v2Unmarshal(appeal, &ap); err != nil {
				rows.Close()
				return nil, err
			}
			v.Appeals = []Appeal{ap}
		}
		d.Attempts = append(d.Attempts, v)
		counts[v.ID] = n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT aa.exam_id,aa.data FROM exam_assignments_v2 aa JOIN exam_storage_routes_v2 r ON r.organization_id=aa.organization_id AND r.exam_id=aa.exam_id AND r.active_storage='V2' WHERE aa.organization_id=? AND aa.division_id=? AND aa.student_account_id=? ORDER BY aa.position_no`, a.OrganizationID, p.DivisionID, a.AccountID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if e := exams[id]; e != nil {
			var as Assignment
			if err = v2Unmarshal(raw, &as); err != nil {
				rows.Close()
				return nil, err
			}
			e.Divisions[p.DivisionID].Assignments = append(e.Divisions[p.DivisionID].Assignments, as)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := []v2StudentResult{}
	for _, id := range order {
		e := exams[id]
		d := e.Divisions[p.DivisionID]
		if at := effectiveAttempt(d, a.AccountID); at != nil {
			row := resultDTO(e, d, at, a)
			row["question_count"] = counts[at.ID]
			out = append(out, v2StudentResult{e, row})
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT h.data,p.data,o.data FROM exam_outside_results_v2 o JOIN exam_headers_v2 h ON h.organization_id=o.organization_id AND h.exam_id=o.exam_id JOIN exam_placements_v2 p ON p.organization_id=o.organization_id AND p.exam_id=o.exam_id AND p.division_id=o.division_id JOIN exam_storage_routes_v2 sr ON sr.organization_id=o.organization_id AND sr.exam_id=o.exam_id AND sr.active_storage='V2' WHERE o.organization_id=? AND o.division_id=? AND o.student_account_id=? ORDER BY o.position_no`, a.OrganizationID, p.DivisionID, a.AccountID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	for rows.Next() {
		var h, pl, raw []byte
		if err = rows.Scan(&h, &pl, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		e := &Exam{}
		d := &Division{}
		var v OutsideResult
		for _, item := range []struct {
			raw    []byte
			target any
		}{{h, e}, {pl, d}, {raw, &v}} {
			if err = v2Unmarshal(item.raw, item.target); err != nil {
				rows.Close()
				return nil, err
			}
		}
		if e.Kind != "outside_lms" {
			rows.Close()
			return nil, fmt.Errorf("outside result on classic exam")
		}
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		e.Divisions = map[int64]*Division{d.ID: d}
		out = append(out, v2StudentResult{e, outsideDTO(e, d, v, a)})
	}
	err = rows.Err()
	rows.Close()
	return out, err
}
