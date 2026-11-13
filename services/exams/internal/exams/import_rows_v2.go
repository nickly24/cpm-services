package exams

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

var importRowsV2Marker = []byte(`{"storage_version":2}`)

func normalizedImportRows(raw []byte) bool {
	var marker struct {
		Version int `json:"storage_version"`
	}
	return DecodeStrict(raw, &marker) == nil && marker.Version == 2
}
func importRowsEncoding(ctx context.Context, tx *sql.Tx, e *Exam, rows []ImportRow) ([]byte, error) {
	mode, err := V2StorageMode(ctx, tx, e.OrganizationID, e.ID)
	if err != nil {
		return nil, err
	}
	if mode == "V2" {
		return importRowsV2Marker, nil
	}
	return json.Marshal(rows)
}
func loadImportRowsV2(ctx context.Context, q V2Querier, id string) ([]ImportRow, error) {
	rr, err := q.QueryContext(ctx, "SELECT data FROM exam_import_rows_v2 WHERE session_id=? ORDER BY position_no", id)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	rows := []ImportRow{}
	for rr.Next() {
		var raw []byte
		var row ImportRow
		if err = rr.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, rr.Err()
}
func saveImportRowsV2(ctx context.Context, tx *sql.Tx, id string, revision int64, rows []ImportRow) error {
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.RowID == "" || len(row.RowID) > 64 || seen[row.RowID] {
			return fmt.Errorf("invalid or duplicate import row identity")
		}
		seen[row.RowID] = true
	}
	hash, err := importValidationHash(rows)
	if err != nil {
		return err
	}
	summary := ImportSummary{Total: len(rows)}
	for _, row := range rows {
		if row.Excluded {
			summary.Excluded++
		} else {
			summary.Included++
			if len(row.Errors) > 0 {
				summary.Errors++
			} else {
				summary.Valid++
			}
		}
	}
	rawSummary, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO exam_import_metadata_v2(session_id,revision,validation_hash,summary) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE revision=VALUES(revision),validation_hash=VALUES(validation_hash),summary=VALUES(summary)", id, revision, hash, rawSummary); err != nil {
		return err
	}
	existing := map[string]string{}
	rr, err := tx.QueryContext(ctx, "SELECT row_id,data_hash FROM exam_import_rows_v2 WHERE session_id=?", id)
	if err != nil {
		return err
	}
	for rr.Next() {
		var key, h string
		if err = rr.Scan(&key, &h); err != nil {
			rr.Close()
			return err
		}
		existing[key] = h
	}
	err = rr.Err()
	rr.Close()
	if err != nil {
		return err
	}
	type rowWrite struct {
		row      ImportRow
		position int
		raw      []byte
		hash     string
	}
	writes := []rowWrite{}
	for i, row := range rows {
		raw, er := json.Marshal(row)
		if er != nil {
			return er
		}
		var canonical any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if er = decoder.Decode(&canonical); er != nil {
			return er
		}
		raw, er = json.Marshal(canonical)
		if er != nil {
			return er
		}
		sum := sha256.Sum256(raw)
		h := hex.EncodeToString(sum[:])
		if existing[row.RowID] != h {
			writes = append(writes, rowWrite{row, i, raw, h})
		}
		delete(existing, row.RowID)
	}
	// Edits retain row identities and positions; only changed records are written.
	for start := 0; start < len(writes); start += 100 {
		end := start + 100
		if end > len(writes) {
			end = len(writes)
		}
		marks := []string{}
		args := []any{}
		for _, v := range writes[start:end] {
			marks = append(marks, "(?,?,?,?,?,?,?,?)")
			args = append(args, id, v.row.RowID, v.row.SourceRow, v.position, v.row.Excluded, len(v.row.Errors) > 0, v.raw, v.hash)
		}
		query := "INSERT INTO exam_import_rows_v2(session_id,row_id,source_row,position_no,excluded,has_errors,data,data_hash) VALUES" + strings.Join(marks, ",") + " ON DUPLICATE KEY UPDATE source_row=VALUES(source_row),position_no=VALUES(position_no),excluded=VALUES(excluded),has_errors=VALUES(has_errors),data=VALUES(data),data_hash=VALUES(data_hash)"
		if _, err = tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	for key := range existing {
		if _, err = tx.ExecContext(ctx, "DELETE FROM exam_import_rows_v2 WHERE session_id=? AND row_id=?", id, key); err != nil {
			return err
		}
	}
	return nil
}
func (s *Server) importPageV2(r *http.Request, a Actor, p Params, e *Exam, kind, id string, page ImportPage) (ImportPreview, error) {
	tx, err := s.DB.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ImportPreview{}, err
	}
	defer tx.Rollback()
	// Scope, session revision, global hash and page share one database snapshot.
	current, err := loadExamMetadata(r.Context(), tx, a.OrganizationID, e.ID)
	if err != nil {
		return ImportPreview{}, err
	}
	if err = importRequestScope(current, a, p, false, kind); err != nil {
		return ImportPreview{}, err
	}
	if err = operationImportScope(r, current, false); err != nil {
		return ImportPreview{}, err
	}
	session, err := loadImportSession(r, tx, a, p, e.ID, kind, id, false)
	if err != nil {
		return ImportPreview{}, err
	}
	if !normalizedImportRows(session.Rows) {
		return ImportPreview{}, Conflict("preview_modified")
	}
	if page.ExpectedRevision != nil && *page.ExpectedRevision != session.Revision {
		return ImportPreview{}, Conflict("preview_modified")
	}
	var revision int64
	var hash string
	var raw []byte
	var summary ImportSummary
	if err = tx.QueryRowContext(r.Context(), "SELECT revision,validation_hash,summary FROM exam_import_metadata_v2 WHERE session_id=?", id).Scan(&revision, &hash, &raw); err != nil {
		return ImportPreview{}, err
	}
	if revision != session.Revision || json.Unmarshal(raw, &summary) != nil {
		return ImportPreview{}, &APIError{503, "invalid_preview_storage"}
	}
	total := summary.Total
	where := "session_id=?"
	if page.OnlyErrors {
		where += " AND excluded=0 AND has_errors=1"
		total = summary.Errors
	}
	offset := page.Offset
	if offset > total {
		offset = total
	}
	rr, err := tx.QueryContext(r.Context(), "SELECT data FROM exam_import_rows_v2 WHERE "+where+" ORDER BY position_no LIMIT ? OFFSET ?", id, page.Limit, offset)
	if err != nil {
		return ImportPreview{}, err
	}
	rows := []ImportRow{}
	for rr.Next() {
		var value []byte
		var row ImportRow
		if err = rr.Scan(&value); err != nil {
			rr.Close()
			return ImportPreview{}, err
		}
		if err = json.Unmarshal(value, &row); err != nil {
			rr.Close()
			return ImportPreview{}, err
		}
		rows = append(rows, row)
	}
	err = rr.Err()
	rr.Close()
	if err != nil {
		return ImportPreview{}, err
	}
	var result any
	if len(session.Result) > 0 {
		result, err = decodeStoredValue(session.Result)
		if err != nil {
			return ImportPreview{}, err
		}
	}
	out := ImportPreview{ID: id, Revision: revision, State: session.State, Kind: kind, ExamID: e.ID, ExamRevision: current.Revision, ConnectedDivisionIDs: allDivisions(current), OrganizationID: a.OrganizationID, DivisionID: p.DivisionID, AccountID: a.AccountID, Filename: session.Filename, SourceHash: session.SourceHash, ValidationHash: hash, Rows: importRowsPublic(rows), Total: total, Limit: page.Limit, Offset: offset, Summary: summary, ErrorReport: []ImportErrorRow{}, ExpiresAt: session.ExpiresAt, Result: result}
	sort.Slice(out.ConnectedDivisionIDs, func(i, j int) bool { return out.ConnectedDivisionIDs[i] < out.ConnectedDivisionIDs[j] })
	end := offset + len(rows)
	if end < total {
		out.HasMore = true
		out.NextOffset = &end
	}
	if len(rows) < page.Limit && end < total {
		return ImportPreview{}, &APIError{503, "invalid_preview_storage"}
	}
	for _, row := range out.Rows {
		if len(row.Errors) > 0 {
			out.ErrorReport = append(out.ErrorReport, ImportErrorRow{row.RowID, row.SourceRow, append([]string(nil), row.Errors...)})
		}
	}
	if err = tx.Commit(); err != nil {
		return ImportPreview{}, err
	}
	return out, nil
}
