package exams

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"
)

// Bank/config edits serialize with other editors and a start snapshot, never
// with votes in unrelated attempts. They do not hydrate any attempt history.
func (s *Server) contentV2(w http.ResponseWriter, r *http.Request, op string, a Actor, p Params, id int64, raw json.RawMessage) bool {
	if r.Method == "GET" || !oneOf(op, "config", "part-create", "part-update", "part-delete", "question-create", "question-update", "question-delete") {
		return false
	}
	mode, err := V2StorageMode(r.Context(), s.DB, a.OrganizationID, id)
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
	if !a.Can(true) {
		failure(w, Denied)
		return true
	}
	initial, err := v2Load(r.Context(), s.DB, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID})
	if err == nil {
		err = operationScope(initial, a, p, op, true)
	}
	if err != nil {
		failure(w, err)
		return true
	}
	key := r.Header.Get("Idempotency-Key")
	if !validateKey(key) {
		failure(w, Bad("idempotency_key_required"))
		return true
	}
	next := int64(0)
	if oneOf(op, "part-create", "question-create") {
		next, err = s.v2Reserve(r.Context(), a.OrganizationID, id)
		if err != nil {
			failure(w, err)
			return true
		}
	}
	out, code, err := s.v2ContentCommand(r, a, p, id, op, raw, key, next)
	if err != nil {
		failure(w, err)
	} else {
		s.attemptChanges.notify(attemptChangeKey{org: a.OrganizationID, exam: id})
		respond(w, code, out)
	}
	return true
}
func (s *Server) v2ContentCommand(r *http.Request, a Actor, p Params, id int64, op string, raw []byte, key string, next int64) (any, int, error) {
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
	var locked int64
	if err = tx.QueryRowContext(ctx, "SELECT exam_id FROM exam_headers_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", a.OrganizationID, id).Scan(&locked); err == sql.ErrNoRows {
		return nil, 0, Missing
	} else if err != nil {
		return nil, 0, err
	}
	e, err := v2Load(ctx, tx, a.OrganizationID, id, v2LoadProfile{Division: p.DivisionID, Bank: true})
	if err != nil {
		return nil, 0, err
	}
	if err = operationScope(e, a, p, op, true); err != nil {
		return nil, 0, err
	}
	if len(response) > 0 {
		value, er := decodeStoredValue(response)
		return value, code, er
	}
	before, err := v2BuildRows(e)
	if err != nil {
		return nil, 0, err
	}
	if next > 0 {
		e.NextID = next
	}
	p.Now = time.Now().UTC()
	out, err := command(e, a, op, p, raw)
	if err != nil {
		return nil, 0, err
	}
	changed, rating := true, false
	if v, ok := out.(map[string]any); ok {
		if c, ok := v["changed"].(bool); ok {
			changed = c
		}
		rating, _ = v["rating_changed"].(bool)
	}
	if changed {
		e.Revision++
		if rating {
			e.Divisions[p.DivisionID].RatingRevision++
		}
		after, er := v2BuildRows(e)
		if er != nil {
			return nil, 0, er
		}
		if er = v2WriteDelta(ctx, tx, before, after); er != nil {
			return nil, 0, er
		}
		if rating {
			if er = sourceChange(ctx, tx, e, []int64{p.DivisionID}, op); er != nil {
				return nil, 0, er
			}
		}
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
	return out, 200, nil
}
