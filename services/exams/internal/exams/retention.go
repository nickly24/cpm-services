package exams

import (
	"context"
	"database/sql"
	"sort"
	"time"
)

type RetentionResult struct {
	ImportsDeleted  int64
	ReceiptsRetired int64
}

// CleanupRetention discards bounded expired preview payloads and old receipt
// responses. The compact receipt key/hash tombstone remains permanently, so an
// expired command cannot become a fresh write after cleanup or process restart.
func CleanupRetention(ctx context.Context, db *sql.DB, now time.Time, limit int) (RetentionResult, error) {
	result := RetentionResult{}
	if limit < 1 || limit > 1000 || now.IsZero() {
		return result, Bad("invalid_cleanup_limit")
	}
	var err error
	result.ImportsDeleted, err = cleanupImportSessions(ctx, db, now.UTC(), limit)
	if err != nil {
		return result, err
	}
	retired, err := db.ExecContext(ctx, "UPDATE exams_receipts_v1 SET response=NULL,status_code=410 WHERE status_code IN(200,201) AND response IS NOT NULL AND created_at<=? ORDER BY created_at LIMIT ?", now.UTC().Add(-ReceiptRetention), limit)
	if err != nil {
		return result, err
	}
	result.ReceiptsRetired, err = retired.RowsAffected()
	return result, err
}

func cleanupImportSessions(ctx context.Context, db *sql.DB, now time.Time, limit int) (int64, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id,organization_id,exam_id FROM exams_imports_v1 WHERE expires_at<=? ORDER BY expires_at,id LIMIT ?", now, limit)
	if err != nil {
		return 0, err
	}
	type target struct {
		id        string
		org, exam int64
	}
	targets := []target{}
	for rows.Next() {
		var v target
		if err = rows.Scan(&v.id, &v.org, &v.exam); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	// Expiry is also a writer: hold the same shared gate as ordinary commands,
	// so a frozen migration keeps its preview snapshot stable until cutover.
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].org != targets[j].org {
			return targets[i].org < targets[j].org
		}
		return targets[i].exam < targets[j].exam
	})
	allowed := map[string]bool{}
	ids := []any{}
	for _, v := range targets {
		key := v2Tuple(v.org, v.exam)
		ok, known := allowed[key]
		if !known {
			mode, er := v2Gate(ctx, tx, v.org, v.exam, false)
			if er != nil {
				if api, isAPI := er.(*APIError); !isAPI || api.Code != "exam_migrating" {
					return 0, er
				}
			} else {
				ok = true
				if mode == "LEGACY" {
					ok, er = retentionLegacyFence(ctx, tx, v.org, v.exam)
					if er != nil {
						return 0, er
					}
				}
			}
			allowed[key] = ok
		}
		if ok {
			ids = append(ids, v.id)
		}
	}
	var deleted int64
	if len(ids) > 0 {
		args := append([]any{now}, ids...)
		out, er := tx.ExecContext(ctx, "DELETE FROM exams_imports_v1 WHERE expires_at<=? AND id IN ("+v2Placeholders(len(ids))+")", args...)
		if er != nil {
			return 0, er
		}
		deleted, err = out.RowsAffected()
		if err != nil {
			return 0, err
		}
	}
	return deleted, tx.Commit()
}

// An absent route row under READ COMMITTED cannot retain a shared row lock.
// Serialize the expiry with the legacy document, which Freeze also locks before
// capturing imports. Re-read admission without taking the route lock again:
// Freeze can own that lock while waiting for this transaction's catalog lock.
func retentionLegacyFence(ctx context.Context, tx *sql.Tx, org, exam int64) (bool, error) {
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM exams_catalog_v1 WHERE organization_id=? AND id=? FOR UPDATE", org, exam).Scan(&id)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	mode, err := V2StorageMode(ctx, tx, org, exam)
	if err != nil {
		return false, err
	}
	return mode == "LEGACY" || mode == "V2", nil
}
