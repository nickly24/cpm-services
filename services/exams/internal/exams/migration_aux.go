package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Scope-bound auxiliary records remain in place. The digest catches any writer
// that ignored freeze without making another exam's traffic block this run.
func migrationAuxHash(ctx context.Context, q V2Querier, org, id int64) (string, error) {
	parts := []string{}
	for _, query := range []string{
		`SELECT JSON_ARRAY(id,organization_id,division_id,account_id,exam_id,kind,revision,state,rows_json,result,expires_at,source_filename,source_hash) FROM exams_imports_v1 WHERE organization_id=? AND exam_id=? ORDER BY id`,
		`SELECT JSON_ARRAY(division_id,account_id,exam_id,question_id,fingerprint) FROM exams_training_progress_v1 WHERE organization_id=? AND exam_id=? ORDER BY division_id,account_id,question_id`,
		`SELECT JSON_ARRAY(division_id,account_id,exam_id,part_id,settings) FROM exams_training_settings_v1 WHERE organization_id=? AND exam_id=? ORDER BY division_id,account_id,part_id`,
	} {
		rows, err := q.QueryContext(ctx, query, org, id)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var raw []byte
			if err = rows.Scan(&raw); err != nil {
				rows.Close()
				return "", err
			}
			canonical, er := migrationJSON(raw)
			if er != nil {
				rows.Close()
				return "", er
			}
			parts = append(parts, migrationHash(canonical))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", err
		}
		parts = append(parts, "/")
	}
	raw, _ := json.Marshal(parts)
	return migrationHash(raw), nil
}

type migrationImport struct {
	ID         string
	Revision   int64
	Raw        []byte
	Normalized bool
	Rows       []ImportRow
	Hash       string
}

func migrationImports(ctx context.Context, q V2Querier, org, id int64) ([]migrationImport, error) {
	rr, err := q.QueryContext(ctx, "SELECT id,revision,rows_json FROM exams_imports_v1 WHERE organization_id=? AND exam_id=? ORDER BY id", org, id)
	if err != nil {
		return nil, err
	}
	out := []migrationImport{}
	for rr.Next() {
		var v migrationImport
		if err = rr.Scan(&v.ID, &v.Revision, &v.Raw); err != nil {
			rr.Close()
			return nil, err
		}
		v.Normalized = normalizedImportRows(v.Raw)
		out = append(out, v)
	}
	err = rr.Err()
	rr.Close()
	if err != nil {
		return nil, err
	}
	for i := range out {
		v := &out[i]
		if v.Normalized {
			v.Rows, err = loadImportRowsV2(ctx, q, v.ID)
		} else {
			err = DecodeStrict(v.Raw, &v.Rows)
		}
		if err != nil {
			return nil, Conflict("migration_invalid_import_rows")
		}
		seen := map[string]bool{}
		for _, r := range v.Rows {
			if r.RowID == "" || len(r.RowID) > 64 || seen[r.RowID] {
				return nil, Conflict("migration_invalid_import_row_identity")
			}
			seen[r.RowID] = true
		}
		v.Hash, err = importValidationHash(v.Rows)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Include private baselines as well as public validation fields. A marker-only
// source hash would miss private CAS corruption in an already-normalized preview.
func migrationImportSourceHash(v migrationImport) (string, error) {
	raw, err := json.Marshal(v.Rows)
	if err != nil {
		return "", err
	}
	raw, err = migrationJSON(raw)
	if err != nil {
		return "", err
	}
	return migrationHash([]byte(migrationHash(v.Raw) + ":" + migrationHash(raw))), nil
}

func migrationCaptureImports(ctx context.Context, tx *sql.Tx, s MigrationStatus) error {
	imports, err := migrationImports(ctx, tx, s.OrganizationID, s.ExamID)
	if err != nil {
		return err
	}
	for _, v := range imports {
		sourceHash, er := migrationImportSourceHash(v)
		if er != nil {
			return er
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO exam_migration_imports_v2(run_id,session_id,source_revision,source_hash,validation_hash,row_count,already_normalized) VALUES(?,?,?,?,?,?,?)", s.RunID, v.ID, v.Revision, sourceHash, v.Hash, len(v.Rows), v.Normalized)
		if err != nil {
			return err
		}
	}
	return nil
}
func migrationImportSummary(rows []ImportRow) ImportSummary {
	s := ImportSummary{Total: len(rows)}
	for _, r := range rows {
		if r.Excluded {
			s.Excluded++
		} else {
			s.Included++
			if len(r.Errors) > 0 {
				s.Errors++
			} else {
				s.Valid++
			}
		}
	}
	return s
}
func (m *MigrationManager) migrationCopyImports(ctx context.Context, s MigrationStatus) error {
	imports, err := migrationImports(ctx, m.DB, s.OrganizationID, s.ExamID)
	if err != nil {
		return err
	}
	for _, v := range imports {
		if v.Normalized {
			continue
		}
		for start := 0; start < len(v.Rows); start += s.BatchSize {
			end := min(start+s.BatchSize, len(v.Rows))
			raws := [][]byte{}
			hashes := []string{}
			for _, row := range v.Rows[start:end] {
				raw, er := json.Marshal(row)
				if er != nil {
					return er
				}
				raw, er = migrationJSON(raw)
				if er != nil {
					return er
				}
				raws = append(raws, raw)
				hashes = append(hashes, migrationHash(raw))
			}
			rawHash, _ := json.Marshal(hashes)
			cp := MigrationCheckpoint{s.RunID, "import:" + v.ID, start / s.BatchSize, end - start, migrationHash(rawHash)}
			err = m.copyBatch(ctx, s, cp, func(tx *sql.Tx) error {
				marks := []string{}
				args := []any{}
				for i, row := range v.Rows[start:end] {
					marks = append(marks, "(?,?,?,?,?,?,?,?)")
					args = append(args, v.ID, row.RowID, row.SourceRow, start+i, row.Excluded, len(row.Errors) > 0, raws[i], hashes[i])
				}
				_, er := tx.ExecContext(ctx, "INSERT INTO exam_import_rows_v2(session_id,row_id,source_row,position_no,excluded,has_errors,data,data_hash) VALUES"+strings.Join(marks, ",")+" ON DUPLICATE KEY UPDATE source_row=VALUES(source_row),position_no=VALUES(position_no),excluded=VALUES(excluded),has_errors=VALUES(has_errors),data=VALUES(data),data_hash=VALUES(data_hash)", args...)
				return er
			})
			if err != nil {
				return err
			}
		}
		summary, _ := json.Marshal(migrationImportSummary(v.Rows))
		cp := MigrationCheckpoint{s.RunID, "import-meta:" + v.ID, 0, 1, migrationHash(append(append([]byte(v.Hash), summary...), []byte(fmt.Sprint(v.Revision))...))}
		if err = m.copyBatch(ctx, s, cp, func(tx *sql.Tx) error {
			_, er := tx.ExecContext(ctx, "INSERT INTO exam_import_metadata_v2(session_id,revision,validation_hash,summary) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE revision=VALUES(revision),validation_hash=VALUES(validation_hash),summary=VALUES(summary)", v.ID, v.Revision, v.Hash, summary)
			return er
		}); err != nil {
			return err
		}
	}
	return nil
}
func migrationVerifyImports(ctx context.Context, q V2Querier, s MigrationStatus) error {
	imports, err := migrationImports(ctx, q, s.OrganizationID, s.ExamID)
	if err != nil {
		return err
	}
	var baseline int
	if err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM exam_migration_imports_v2 WHERE run_id=?", s.RunID).Scan(&baseline); err != nil {
		return err
	}
	if baseline != len(imports) {
		return Conflict("migration_imports_changed")
	}
	for _, v := range imports {
		var rev int64
		var source, hash string
		var count int
		var normalized bool
		if err = q.QueryRowContext(ctx, "SELECT source_revision,source_hash,validation_hash,row_count,already_normalized FROM exam_migration_imports_v2 WHERE run_id=? AND session_id=?", s.RunID, v.ID).Scan(&rev, &source, &hash, &count, &normalized); err != nil {
			return err
		}
		sourceHash, er := migrationImportSourceHash(v)
		if er != nil {
			return er
		}
		if rev != v.Revision || source != sourceHash || hash != v.Hash || count != len(v.Rows) || normalized != v.Normalized {
			return Conflict("migration_imports_changed")
		}
		var currentRevision int64
		var currentHash string
		var summary []byte
		if err = q.QueryRowContext(ctx, "SELECT revision,validation_hash,summary FROM exam_import_metadata_v2 WHERE session_id=?", v.ID).Scan(&currentRevision, &currentHash, &summary); err != nil {
			return err
		}
		wantSummary, _ := json.Marshal(migrationImportSummary(v.Rows))
		wantSummary, _ = migrationJSON(wantSummary)
		actualSummary, er := migrationJSON(summary)
		if er != nil {
			return er
		}
		if currentRevision != rev || currentHash != hash || string(actualSummary) != string(wantSummary) {
			return Conflict("migration_import_metadata_mismatch")
		}
		rr, er := q.QueryContext(ctx, "SELECT row_id,source_row,position_no,excluded,has_errors,data,data_hash FROM exam_import_rows_v2 WHERE session_id=? ORDER BY position_no", v.ID)
		if er != nil {
			return er
		}
		position := 0
		for rr.Next() {
			var rowID, storedHash string
			var sourceRow, pos int
			var excluded, hasErrors bool
			var raw []byte
			if er = rr.Scan(&rowID, &sourceRow, &pos, &excluded, &hasErrors, &raw, &storedHash); er != nil {
				rr.Close()
				return er
			}
			if position >= len(v.Rows) {
				rr.Close()
				return Conflict("migration_import_row_count")
			}
			row := v.Rows[position]
			want, _ := json.Marshal(row)
			want, er = migrationJSON(want)
			if er != nil {
				rr.Close()
				return er
			}
			actual, er := migrationJSON(raw)
			if er != nil {
				rr.Close()
				return er
			}
			if pos != position || rowID != row.RowID || sourceRow != row.SourceRow || excluded != row.Excluded || hasErrors != (len(row.Errors) > 0) || string(want) != string(actual) || storedHash != migrationHash(want) {
				rr.Close()
				return Conflict("migration_import_row_mismatch")
			}
			position++
		}
		err = rr.Err()
		rr.Close()
		if err != nil {
			return err
		}
		if position != len(v.Rows) {
			return Conflict("migration_import_row_count")
		}
	}
	return nil
}

func migrationCaptureReceipts(ctx context.Context, tx *sql.Tx, s MigrationStatus, divisions []int64) error {
	if len(divisions) == 0 {
		return nil
	}
	args := []any{s.RunID, s.OrganizationID}
	args = append(args, v2IDArgs(divisions)...)
	_, err := tx.ExecContext(ctx, "INSERT INTO exam_migration_receipts_v2(run_id,organization_id,account_id,idempotency_key,division_id,request_hash,response_hash,status_code,created_at) SELECT ?,organization_id,account_id,idempotency_key,division_id,request_hash,SHA2(CAST(response AS CHAR),256),status_code,created_at FROM exams_receipts_v1 WHERE organization_id=? AND division_id IN ("+v2Placeholders(len(divisions))+")", args...)
	return err
}
func migrationVerifyReceipts(ctx context.Context, q V2Querier, s MigrationStatus) error {
	rows, err := q.QueryContext(ctx, `SELECT old.request_hash,old.division_id,old.response_hash,old.status_code,old.created_at,current.request_hash,current.division_id,SHA2(CAST(current.response AS CHAR),256),current.status_code,current.created_at FROM exam_migration_receipts_v2 old LEFT JOIN exams_receipts_v1 current ON current.organization_id=old.organization_id AND current.account_id=old.account_id AND current.idempotency_key=old.idempotency_key WHERE old.run_id=?`, s.RunID)
	if err != nil {
		return err
	}
	defer rows.Close()
	now := time.Now().UTC()
	for rows.Next() {
		var oldRequest string
		var oldDiv int64
		var oldBody, request, body sql.NullString
		var oldCode int
		var division, code sql.NullInt64
		var oldCreated time.Time
		var created sql.NullTime
		if err = rows.Scan(&oldRequest, &oldDiv, &oldBody, &oldCode, &oldCreated, &request, &division, &body, &code, &created); err != nil {
			return err
		}
		if !request.Valid || request.String != oldRequest || !division.Valid || division.Int64 != oldDiv || !created.Valid || !created.Time.Equal(oldCreated) {
			return Conflict("migration_receipt_identity_changed")
		}
		if int(code.Int64) == oldCode && body == oldBody {
			continue
		}
		// The normal seven-day retention transition can only remove a successful
		// response body. It cannot reset identity, extend expiry, or restore a body.
		if oldCode >= 200 && oldCode < 300 && !now.Before(oldCreated.Add(7*24*time.Hour)) && code.Int64 == 410 && !body.Valid {
			continue
		}
		return Conflict("migration_receipt_response_changed")
	}
	return rows.Err()
}
