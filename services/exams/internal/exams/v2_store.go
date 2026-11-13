package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// V2Querier permits consistent reads from either DB or an existing transaction.
type V2Querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func v2AbsentSchema(err error) bool {
	var my *mysql.MySQLError
	return errors.As(err, &my) && my.Number == 1146
}

// A missing routing row is legacy only when no normalized snapshot exists.
// Losing routing metadata after cutover must never expose the archived JSON.
func v2LegacyFallback(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, org, id int64) (string, error) {
	statement := "SELECT 1 FROM exam_headers_v2 WHERE organization_id=?"
	args := []any{org}
	if id > 0 {
		statement += " AND exam_id=?"
		args = append(args, id)
	}
	statement += " LIMIT 1"
	var found int
	err := q.QueryRowContext(ctx, statement, args...).Scan(&found)
	if err == sql.ErrNoRows || v2AbsentSchema(err) {
		return "LEGACY", nil
	}
	if err != nil {
		return "", err
	}
	return "", &APIError{503, "storage_route_missing"}
}
func V2StorageMode(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, org, id int64) (string, error) {
	var mode string
	err := q.QueryRowContext(ctx, "SELECT mode FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", org, id).Scan(&mode)
	if err == sql.ErrNoRows || v2AbsentSchema(err) {
		return v2LegacyFallback(ctx, q, org, id)
	}
	return mode, err
}

// V2ReadStorage is independent of write admission: freezing a V2 exam never
// sends readers back to the stale archived legacy document.
func V2ReadStorage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, org, id int64) (string, error) {
	var owner string
	err := q.QueryRowContext(ctx, "SELECT active_storage FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", org, id).Scan(&owner)
	if err == sql.ErrNoRows || v2AbsentSchema(err) {
		return v2LegacyFallback(ctx, q, org, id)
	}
	if err != nil {
		return "", err
	}
	if owner != "LEGACY" && owner != "V2" {
		return "", fmt.Errorf("invalid storage owner")
	}
	return owner, nil
}
func SetV2Route(ctx context.Context, tx *sql.Tx, org, id int64, mode string) error {
	if !oneOf(mode, "LEGACY", "FROZEN", "COPYING", "VERIFIED", "V2") {
		return Bad("invalid_storage_mode")
	}
	var owner string
	er := tx.QueryRowContext(ctx, "SELECT active_storage FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", org, id).Scan(&owner)
	if er != nil && er != sql.ErrNoRows {
		return er
	}
	if mode == "LEGACY" && owner == "V2" {
		return Conflict("unsafe_storage_rollback")
	}
	active := "LEGACY"
	if mode == "V2" {
		active = "V2"
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO exam_storage_routes_v2(organization_id,exam_id,mode,active_storage) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE mode=VALUES(mode),active_storage=IF(VALUES(mode)='V2','V2',active_storage),epoch=epoch+1", org, id, mode, active)
	return err
}

func v2Gate(ctx context.Context, tx *sql.Tx, org, id int64, exclusive bool) (string, error) {
	clause := " FOR SHARE"
	if exclusive {
		clause = " FOR UPDATE"
	}
	var mode string
	err := tx.QueryRowContext(ctx, "SELECT mode FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?"+clause, org, id).Scan(&mode)
	if err == sql.ErrNoRows || v2AbsentSchema(err) {
		return v2LegacyFallback(ctx, tx, org, id)
	}
	if err != nil {
		return "", err
	}
	if mode != "V2" && mode != "LEGACY" {
		return "", &APIError{503, "exam_migrating"}
	}
	return mode, nil
}
func v2Placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
func v2Where(keys []string) string {
	v := make([]string, len(keys))
	for i, k := range keys {
		v[i] = k + "=?"
	}
	return strings.Join(v, " AND ")
}
func v2UpsertNode(ctx context.Context, tx *sql.Tx, table string, n v2Node) error {
	return v2UpsertNodes(ctx, tx, table, []v2Node{n})
}
func v2UpsertNodes(ctx context.Context, tx *sql.Tx, table string, nodes []v2Node) error {
	def := v2Tables[table]
	cols := append(append(append([]string{}, def.Keys...), def.Columns...), "data", "data_hash")
	sets := []string{}
	for _, col := range append(append([]string{}, def.Columns...), "data", "data_hash") {
		sets = append(sets, col+"=VALUES("+col+")")
	}
	for start := 0; start < len(nodes); start += 100 {
		end := min(start+100, len(nodes))
		args := []any{}
		values := []string{}
		for _, n := range nodes[start:end] {
			args = append(args, n.Key...)
			args = append(args, n.Values...)
			args = append(args, n.Data, n.Hash)
			values = append(values, "("+v2Placeholders(len(cols))+")")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"("+strings.Join(cols, ",")+") VALUES"+strings.Join(values, ",")+" ON DUPLICATE KEY UPDATE "+strings.Join(sets, ","), args...); err != nil {
			return err
		}
	}
	return nil
}
func v2WriteDelta(ctx context.Context, tx *sql.Tx, before, after v2Rows) error {
	if err := v2ValidateRows(after); err != nil {
		return err
	}
	// Children disappear before parents; immutable definitions remain until exam deletion.
	for i := len(v2TableOrder) - 1; i >= 0; i-- {
		table := v2TableOrder[i]
		if strings.HasPrefix(table, "exam_definition") {
			continue
		}
		for key, old := range before[table] {
			if _, ok := after[table][key]; ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+v2Where(v2Tables[table].Keys), old.Key...); err != nil {
				return err
			}
		}
	}
	for _, table := range v2TableOrder {
		keys := []string{}
		for k := range after[table] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		changed := []v2Node{}
		for _, key := range keys {
			n := after[table][key]
			if old, ok := before[table][key]; ok && old.Hash == n.Hash {
				continue
			}
			changed = append(changed, n)
		}
		if err := v2UpsertNodes(ctx, tx, table, changed); err != nil {
			return err
		}
	}

	return nil
}

// StoreV2Snapshot writes a complete relational snapshot, without activating it or
// emitting domain events. Caller must hold an exclusive storage gate/freeze.
func StoreV2Snapshot(ctx context.Context, tx *sql.Tx, e *Exam) error {
	rows, err := v2BuildRows(e)
	if err != nil {
		return err
	}
	if err = v2ValidateRows(rows); err != nil {
		return err
	}
	before := v2Rows{}
	for table, def := range v2Tables {
		rr, err := tx.QueryContext(ctx, "SELECT "+strings.Join(def.Keys, ",")+",data_hash FROM "+table+" WHERE organization_id=? AND exam_id=?", e.OrganizationID, e.ID)
		if err != nil {
			return err
		}
		for rr.Next() {
			ks := make([]string, len(def.Keys))
			dest := make([]any, len(ks)+1)
			for i := range ks {
				dest[i] = &ks[i]
			}
			var hash string
			dest[len(ks)] = &hash
			if err = rr.Scan(dest...); err != nil {
				rr.Close()
				return err
			}
			key := make([]any, len(ks))
			for i, v := range ks {
				if def.Keys[i] == "definition_key" {
					key[i] = v
				} else {
					x, er := strconv.ParseInt(v, 10, 64)
					if er != nil {
						rr.Close()
						return er
					}
					key[i] = x
				}
			}
			enc, _ := json.Marshal(key)
			if before[table] == nil {
				before[table] = map[string]v2Node{}
			}
			before[table][string(enc)] = v2Node{Key: key, Hash: hash}
		}
		err = rr.Err()
		rr.Close()
		if err != nil {
			return err
		}
	}
	if err = v2WriteDelta(ctx, tx, before, rows); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO exam_id_blocks_v2(organization_id,exam_id,next_id) VALUES(?,?,?) ON DUPLICATE KEY UPDATE next_id=GREATEST(next_id,VALUES(next_id))", e.OrganizationID, e.ID, e.NextID)
	return err
}
func DeleteV2Snapshot(ctx context.Context, tx *sql.Tx, org, id int64) error {
	names := make([]string, 0, len(v2Tables))
	for table := range v2Tables {
		names = append(names, table)
	}
	sort.Strings(names)
	for _, table := range names {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE organization_id=? AND exam_id=?", org, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM exam_id_blocks_v2 WHERE organization_id=? AND exam_id=?", org, id)
	return err
}

// ReserveV2IDs commits a short allocator transaction before any attempt lock.
// Gaps after a crash are intentional; a reserved ID is never reused.
func ReserveV2IDs(ctx context.Context, db *sql.DB, org, id, count int64) (int64, error) {
	if count < 1 || count > 65536 {
		return 0, Bad("invalid_id_reservation")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	mode, er := v2Gate(ctx, tx, org, id, false)
	if er != nil {
		return 0, er
	}
	if mode != "V2" {
		return 0, Conflict("storage_route_changed")
	}
	var n int64
	if err = tx.QueryRowContext(ctx, "SELECT next_id FROM exam_id_blocks_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", org, id).Scan(&n); err != nil {
		return 0, err
	}
	if n < 0 || n > 9007199254740991-count {
		return 0, unprocessable("identifier_capacity_exceeded")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE exam_id_blocks_v2 SET next_id=? WHERE organization_id=? AND exam_id=?", n+count, org, id); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

type v2RawRow struct {
	Key                 map[string]string
	Data                []byte
	OVStatus, OVComment sql.NullString
	OVRevision          int64
}

func (v v2RawRow) num(k string) int64 { n, _ := strconv.ParseInt(v.Key[k], 10, 64); return n }
func v2Read(ctx context.Context, q V2Querier, table string, org, id int64, where string, args []any, projection string) ([]v2RawRow, error) {
	def, ok := v2Tables[table]
	if !ok {
		return nil, fmt.Errorf("invalid table")
	}
	data := "data"
	if projection != "" {
		data = projection
	}
	cols := strings.Join(def.Keys, ",") + "," + data
	if table == "exam_attempts_v2" {
		cols += ",ov_status,ov_comment,ov_revision"
	}
	order := ""
	for _, col := range def.Columns {
		if col == "position_no" {
			order = " ORDER BY position_no"
			break
		}
	}
	if table == "exam_presented_questions_v2" {
		order = " ORDER BY sequence_no"
	}
	if table == "exam_rounds_v2" {
		order = " ORDER BY round_no"
	}
	all := append([]any{org, id}, args...)
	rr, err := q.QueryContext(ctx, "SELECT "+cols+" FROM "+table+" WHERE organization_id=? AND exam_id=?"+where+order, all...)
	if err != nil {
		return nil, err
	}
	defer rr.Close()
	out := []v2RawRow{}
	for rr.Next() {
		row := v2RawRow{Key: map[string]string{}}
		keys := make([]string, len(def.Keys))
		dest := make([]any, 0, len(keys)+4)
		for i := range keys {
			dest = append(dest, &keys[i])
		}
		dest = append(dest, &row.Data)
		if table == "exam_attempts_v2" {
			dest = append(dest, &row.OVStatus, &row.OVComment, &row.OVRevision)
		}
		if err = rr.Scan(dest...); err != nil {
			return nil, err
		}
		for i, k := range def.Keys {
			row.Key[k] = keys[i]
		}
		out = append(out, row)
	}
	return out, rr.Err()
}
