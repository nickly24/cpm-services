package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type v2IDBlock struct{ Next, End int64 }
type v2Allocator struct {
	mu     sync.Mutex
	blocks map[string]v2IDBlock
}

func (s *Server) v2Reserve(ctx context.Context, org, id int64) (int64, error) {
	s.v2Allocator.mu.Lock()
	defer s.v2Allocator.mu.Unlock()
	if s.v2Allocator.blocks == nil {
		s.v2Allocator.blocks = map[string]v2IDBlock{}
	}
	key := v2Tuple(org, id)
	b := s.v2Allocator.blocks[key]
	const commandSize int64 = 8
	if b.Next+commandSize > b.End {
		n, err := ReserveV2IDs(ctx, s.DB, org, id, 256)
		if err != nil {
			return 0, err
		}
		b = v2IDBlock{n, n + 256}
	}
	n := b.Next
	b.Next += commandSize
	s.v2Allocator.blocks[key] = b
	return n, nil
}
func v2HotOperation(op string) bool {
	return oneOf(op, "ensure", "ready", "start", "vote", "next-question", "replace-question", "ov")
}
func v2AttemptRead(op string) bool {
	return oneOf(op, "attempt", "workspace", "state", "protocol", "rounds", "appeals")
}
func v2Access(e *Exam, a Actor, op string, p Params, mut bool) error {
	if p.DivisionID < 1 {
		return Bad("division_context_required")
	}
	if err := operationScope(e, a, p, op, mut && !(v2HotOperation(op) && !(op == "ov" && a.Can(true)))); err != nil {
		return err
	}
	if mut {
		return authorizeCommand(e, a, op, p)
	}
	return nil
}
func (s *Server) operationV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64, raw json.RawMessage) bool {
	if s.appealsPageV2(w, r, op, a, p, id) {
		return true
	}
	if s.simpleQueryV2(w, r, op, a, p, id) {
		return true
	}
	if s.contentV2(w, r, op, a, p, id, raw) {
		return true
	}
	if !v2HotOperation(op) && !v2AttemptRead(op) {
		return false
	}
	mut := r.Method != "GET"
	readMode := V2ReadStorage
	if mut {
		readMode = V2StorageMode
	}
	mode, err := readMode(r.Context(), s.DB, a.OrganizationID, id)
	if err != nil {
		failure(w, err)
		return true
	}
	if mut && mode != "V2" && mode != "LEGACY" {
		w.Header().Set("Retry-After", "2")
		failure(w, &APIError{503, "exam_migrating"})
		return true
	}
	if mode != "V2" {
		return false
	}
	profile := v2LoadProfile{Division: p.DivisionID, Student: p.StudentID, Attempt: p.AttemptID, Assignment: p.AssignmentID, Assignments: true, Attempts: true, Live: op != "protocol" && op != "rounds", IndexBank: op == "start", CountBank: op != "start", LatestAppeal: v2HotOperation(op)}
	if p.DivisionID < 1 {
		failure(w, Bad("division_context_required"))
		return true
	}
	if !mut && op == "state" {
		s.v2AttemptState(w, r, a, id, p)
		return true
	}
	if !mut {
		tx, er := s.DB.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if er != nil {
			failure(w, er)
			return true
		}
		defer tx.Rollback()
		var e *Exam
		if op == "workspace" || op == "attempt" {
			e, er = v2Workspace(r.Context(), tx, a.OrganizationID, id, p.DivisionID, p.AttemptID)
			// The old attempt endpoint retains its embedded appeal history for
			// compatibility; its bank and protocol still use the bounded reader.
			if er == nil && op == "attempt" {
				at := &e.Divisions[p.DivisionID].Attempts[0]
				if at.Status == "completed" && a.Can(false) {
					var rows []v2RawRow
					rows, er = v2Read(r.Context(), tx, "exam_appeals_v2", a.OrganizationID, id, " AND division_id=? AND attempt_id=?", []any{p.DivisionID, p.AttemptID}, "")
					at.Appeals = nil
					for _, row := range rows {
						var ap Appeal
						if er = v2Unmarshal(row.Data, &ap); er != nil {
							break
						}
						at.Appeals = append(at.Appeals, ap)
					}
				}
			}
		} else {
			e, er = v2Load(r.Context(), tx, a.OrganizationID, id, profile)
		}
		if er == nil {
			er = v2Access(e, a, op, p, false)
		}
		var out any
		if er == nil {
			out, er = Query(e, a, op, p)
		}
		if er != nil {
			failure(w, er)
			return true
		}
		respond(w, 200, out)
		return true
	}
	var initial *Exam
	if op == "ensure" {
		var student int64
		err = s.DB.QueryRowContext(r.Context(), "SELECT student_account_id FROM exam_assignments_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=?", a.OrganizationID, id, p.DivisionID, p.AssignmentID).Scan(&student)
		if err == sql.ErrNoRows {
			err = Missing
		}
		if err == nil {
			initial, err = v2Load(r.Context(), s.DB, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID})
		}
		if err == nil {
			d := initial.Divisions[p.DivisionID]
			if d == nil {
				err = Missing
			} else {
				err = v2FillStudentAssignments(r.Context(), s.DB, initial, d, student)
			}
		}
	} else {
		initial, err = v2ThinAttempt(r.Context(), s.DB, a.OrganizationID, id, p.DivisionID, p.AttemptID, false)
		if err == nil && needsReferences(op) {
			d := initial.Divisions[p.DivisionID]
			err = v2FillStudentAssignments(r.Context(), s.DB, initial, d, d.Attempts[0].Student.AccountID)
		}
	}
	if err == nil {
		err = v2Access(initial, a, op, p, true)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	if needsReferences(op) {
		ids := operationMemberIDs(initial, op, p, raw)
		members, er := s.Deps.References(r, a.OrganizationID, []int64{p.DivisionID}, initial.DirectionID, uniqueIDs(ids))
		if er != nil {
			failure(w, er)
			return true
		}
		p.Members = scopeMembers(members, p.DivisionID)
	}
	key := r.Header.Get("Idempotency-Key")
	if !validateKey(key) {
		failure(w, Bad("idempotency_key_required"))
		return true
	}
	if op == "vote" {
		at := &initial.Divisions[p.DivisionID].Attempts[0]
		if at.Status == "in_progress" && at.DefinitionKey != "" {
			if _, err = s.v2VoteDefinitions.load(r.Context(), s.DB, a.OrganizationID, id, at.DefinitionKey); err != nil {
				failure(w, err)
				return true
			}
		}
	}
	next := int64(0)
	if oneOf(op, "ensure", "start", "vote", "next-question", "replace-question") {
		next, err = s.v2Reserve(r.Context(), a.OrganizationID, id)
		if err != nil {
			failure(w, err)
			return true
		}
	}
	out, code, err := s.v2AttemptCommand(r, a, p, id, op, raw, key, next, profile)
	if err != nil {
		failure(w, err)
	} else {
		respond(w, code, out)
	}
	return true
}
func (s *Server) v2AttemptCommand(r *http.Request, a Actor, p Params, id int64, op string, raw []byte, key string, next int64, profile v2LoadProfile) (any, int, error) {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	mode, err := v2Gate(ctx, tx, a.OrganizationID, id, false)
	if err != nil {
		return nil, 0, err
	}
	if mode != "V2" {
		return nil, 0, Conflict("storage_route_changed")
	}
	hash := requestHash(r, a, raw)
	_, err = tx.ExecContext(ctx, "INSERT INTO exams_receipts_v1(organization_id,account_id,idempotency_key,division_id,request_hash) VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE idempotency_key=idempotency_key", a.OrganizationID, a.AccountID, key, p.DivisionID, hash)
	if err != nil {
		return nil, 0, err
	}
	var oldHash string
	var response []byte
	var code int
	var created time.Time
	if err = tx.QueryRowContext(ctx, "SELECT request_hash,response,status_code,created_at FROM exams_receipts_v1 WHERE organization_id=? AND account_id=? AND idempotency_key=? FOR UPDATE", a.OrganizationID, a.AccountID, key).Scan(&oldHash, &response, &code, &created); err != nil {
		return nil, 0, err
	}
	if oldHash != hash {
		return nil, 0, Conflict("idempotency_key_reused")
	}
	if code == 410 || !created.Add(ReceiptRetention).After(time.Now().UTC()) {
		return nil, 0, &APIError{410, "idempotency_expired"}
	}
	position := 0
	var e *Exam
	if op == "vote" {
		e, err = v2ReadAttempt(ctx, tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, false, &position)
	} else if op == "ensure" {
		var aid int64
		err = tx.QueryRowContext(ctx, "SELECT id FROM exam_assignments_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=? FOR UPDATE", a.OrganizationID, id, p.DivisionID, p.AssignmentID).Scan(&aid)
	} else {
		err = tx.QueryRowContext(ctx, "SELECT position_no FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=? FOR UPDATE", a.OrganizationID, id, p.DivisionID, p.AttemptID).Scan(&position)
	}
	if err == sql.ErrNoRows {
		return nil, 0, Missing
	}
	if err != nil {
		return nil, 0, err
	}
	if oneOf(op, "ensure", "ready", "start") {
		var header int64
		if err = tx.QueryRowContext(ctx, "SELECT exam_id FROM exam_headers_v2 WHERE organization_id=? AND exam_id=? FOR SHARE", a.OrganizationID, id).Scan(&header); err != nil {
			return nil, 0, err
		}
	}
	if op == "vote" {
		if err = v2Access(e, a, op, p, true); err != nil {
			return nil, 0, err
		}
		if len(response) > 0 {
			out, er := decodeStoredValue(response)
			return out, code, er
		}
		at := &e.Divisions[p.DivisionID].Attempts[0]
		if at.Status == "in_progress" && at.DefinitionKey != "" {
			def, er := s.v2VoteDefinitions.load(ctx, tx, a.OrganizationID, id, at.DefinitionKey)
			if er != nil {
				return nil, 0, er
			}
			v2RestoreAttemptConfig(at, def.Config)
			at.Parts = def.Parts
			if err = v2ReadProgress(ctx, tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, at); err != nil {
				return nil, 0, err
			}
			if err = v2ReadCurrentQuestion(ctx, tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, at); err != nil {
				return nil, 0, err
			}
		}
		if err = v2LoadVoteFinish(ctx, tx, e, e.Divisions[p.DivisionID], at, raw); err != nil {
			return nil, 0, err
		}
	} else if op == "ov" {
		e, err = v2Workspace(ctx, tx, a.OrganizationID, id, p.DivisionID, p.AttemptID)
	} else {
		e, err = v2Load(ctx, tx, a.OrganizationID, id, profile)
	}
	if err != nil {
		return nil, 0, err
	}
	if err = v2Access(e, a, op, p, true); err != nil {
		return nil, 0, err
	}
	if len(response) > 0 {
		out, er := decodeStoredValue(response)
		return out, code, er
	}
	d := e.Divisions[p.DivisionID]
	if d == nil {
		return nil, 0, Missing
	}
	var previous *Attempt
	if op == "ensure" {
		previous = assignmentAttempt(d, p.AssignmentID)
		if previous != nil {
			if err = tx.QueryRowContext(ctx, "SELECT position_no FROM exam_attempts_v2 WHERE organization_id=? AND exam_id=? AND division_id=? AND id=?", a.OrganizationID, id, p.DivisionID, previous.ID).Scan(&position); err != nil {
				return nil, 0, err
			}
		}
	} else {
		ix := attemptIndex(d, p.AttemptID)
		if ix < 0 {
			return nil, 0, Missing
		}
		previous = &d.Attempts[ix]
	}
	before := v2Rows{}
	if previous != nil {
		if err = v2AddAttempt(before, e, d, previous, position, false); err != nil {
			return nil, 0, err
		}
	}
	e.NextID = next
	divisionRevision := d.Revision
	p.Now = time.Now().UTC()
	out, err := command(e, a, op, p, raw)
	if err != nil {
		return nil, 0, err
	}
	var at *Attempt
	if op == "ensure" {
		at = assignmentAttempt(d, p.AssignmentID)
		if previous == nil && at != nil {
			position = int(at.ID)
		}
	} else {
		ix := attemptIndex(d, p.AttemptID)
		if ix >= 0 {
			at = &d.Attempts[ix]
		}
	}
	if at == nil {
		return nil, 0, Missing
	}
	if at.StartedAt != nil && at.DefinitionKey == "" {
		if err = tx.QueryRowContext(ctx, "SELECT definition_key FROM exam_placements_v2 WHERE organization_id=? AND exam_id=? AND division_id=?", a.OrganizationID, id, p.DivisionID).Scan(&at.DefinitionKey); err != nil {
			return nil, 0, err
		}
		if at.DefinitionKey == "" {
			return nil, 0, unprocessable("question_pool_exhausted")
		}
	}
	if q := currentQuestion(at); q != nil && at.DefinitionKey != "" && (op != "vote" || out.(map[string]any)["outcome"] == "next_extra") {
		var data []byte
		if err = tx.QueryRowContext(ctx, "SELECT data FROM exam_definition_questions_v2 WHERE organization_id=? AND exam_id=? AND definition_key=? AND id=?", a.OrganizationID, id, at.DefinitionKey, q.Question.ID).Scan(&data); err != nil {
			return nil, 0, err
		}
		if err = v2Unmarshal(data, &q.Question); err != nil {
			return nil, 0, err
		}
	}
	after := v2Rows{}
	if err = v2AddAttempt(after, e, d, at, position, false); err != nil {
		return nil, 0, err
	}
	if err = v2WriteDelta(ctx, tx, before, after); err != nil {
		return nil, 0, err
	}
	m, ok := out.(map[string]any)
	if ok {
		d.Revision = divisionRevision
		if changed, _ := m["rating_changed"].(bool); changed {
			if err = v2AdvanceResultSource(ctx, tx, e, d); err != nil {
				return nil, 0, err
			}
			if err = sourceChange(ctx, tx, e, []int64{d.ID}, op); err != nil {
				return nil, 0, err
			}
		}
		m["attempt"] = attemptDTO(e, d, at, a, p)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, 0, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE exams_receipts_v1 SET response=?,status_code=200 WHERE organization_id=? AND account_id=? AND idempotency_key=?", encoded, a.OrganizationID, a.AccountID, key); err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	if p.AttemptID > 0 {
		s.attemptChanges.notify(attemptChangeKey{a.OrganizationID, id, p.DivisionID, p.AttemptID})
	}
	return out, 200, nil
}
func v2AdvanceResultSource(ctx context.Context, tx *sql.Tx, e *Exam, d *Division) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM exam_headers_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", e.OrganizationID, e.ID).Scan(&raw); err != nil {
		return err
	}
	var meta Exam
	if err := v2Unmarshal(raw, &meta); err != nil {
		return err
	}
	meta.Revision++
	e.Revision = meta.Revision
	rows := v2Rows{}
	if err := rows.put("exam_headers_v2", []any{e.OrganizationID, e.ID}, []any{meta.OwnerDivisionID, meta.DirectionID, meta.Name, meta.Kind}, meta); err != nil {
		return err
	}
	var definition string
	if err := tx.QueryRowContext(ctx, "SELECT data,definition_key FROM exam_placements_v2 WHERE organization_id=? AND exam_id=? AND division_id=? FOR UPDATE", e.OrganizationID, e.ID, d.ID).Scan(&raw, &definition); err != nil {
		return err
	}
	var dm Division
	if err := v2Unmarshal(raw, &dm); err != nil {
		return err
	}
	dm.Revision++
	dm.RatingRevision++
	d.Revision = dm.Revision
	d.RatingRevision = dm.RatingRevision
	if err := rows.put("exam_placements_v2", []any{e.OrganizationID, e.ID, d.ID}, []any{definition}, dm); err != nil {
		return err
	}
	return v2WriteDelta(ctx, tx, nil, rows)
}
