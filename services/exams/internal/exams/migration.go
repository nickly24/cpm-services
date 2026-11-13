package exams

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const MigrationConverterVersion = "exams-v2-2026-11-13.2"

type MigrationManager struct {
	DB        *sql.DB
	BatchSize int
	// AfterBatch runs after a committed checkpoint; errors simulate an interrupted
	// process without rolling back acknowledged progress. Production CLI leaves nil.
	AfterBatch func(MigrationCheckpoint) error
}
type MigrationCheckpoint struct {
	RunID string `json:"run_id"`
	Phase string `json:"phase"`
	Batch int    `json:"batch"`
	Rows  int    `json:"rows"`
	Hash  string `json:"hash"`
}
type MigrationStatus struct {
	RunID            string           `json:"run_id"`
	OrganizationID   int64            `json:"organization_id"`
	ExamID           int64            `json:"exam_id"`
	ConverterVersion string           `json:"converter_version"`
	Status           string           `json:"status"`
	RouteEpoch       int64            `json:"route_epoch"`
	BatchSize        int              `json:"batch_size"`
	SourceRevision   int64            `json:"source_revision"`
	SourceNextID     int64            `json:"source_next_id"`
	SourceHash       string           `json:"source_hash"`
	BusinessHash     string           `json:"business_hash"`
	AuxiliaryHash    string           `json:"auxiliary_hash"`
	Counts           map[string]int64 `json:"counts"`
	VerifiedHash     *string          `json:"verified_hash,omitempty"`
	FrozenAt         time.Time        `json:"frozen_at"`
	Checkpoints      int              `json:"checkpoints"`
}
type MigrationInspection struct {
	OrganizationID int64            `json:"organization_id"`
	ExamID         int64            `json:"exam_id"`
	ActiveStorage  string           `json:"active_storage"`
	Mode           string           `json:"mode"`
	SourceRevision int64            `json:"source_revision"`
	NextID         int64            `json:"next_id"`
	SourceHash     string           `json:"source_hash"`
	BusinessHash   string           `json:"business_hash"`
	Counts         map[string]int64 `json:"counts"`
	DryRun         bool             `json:"dry_run"`
}

func migrationHash(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }
func migrationJSON(raw []byte) ([]byte, error) {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
func migrationScope(org, id int64) error {
	if org < 1 || id < 1 {
		return Bad("migration_scope_required")
	}
	return nil
}
func (m *MigrationManager) size() int {
	if m.BatchSize <= 0 {
		return 100
	}
	return min(m.BatchSize, 1000)
}
func migrationSource(ctx context.Context, q V2Querier, org, id int64, lock bool) ([]byte, int64, int64, error) {
	statement := "SELECT document,next_id,revision FROM exams_catalog_v1 WHERE organization_id=? AND id=?"
	if lock {
		statement += " FOR UPDATE"
	}
	var raw []byte
	var next, revision int64
	err := q.QueryRowContext(ctx, statement, org, id).Scan(&raw, &next, &revision)
	if err == sql.ErrNoRows {
		err = Missing
	}
	return raw, next, revision, err
}
func (m *MigrationManager) Inspect(ctx context.Context, org, id int64) (MigrationInspection, error) {
	out := MigrationInspection{OrganizationID: org, ExamID: id, DryRun: true}
	if err := migrationScope(org, id); err != nil {
		return out, err
	}
	tx, err := m.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	out.Mode, err = V2StorageMode(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	out.ActiveStorage, err = V2ReadStorage(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	raw, next, rev, err := migrationSource(ctx, tx, org, id, false)
	if err != nil {
		return out, err
	}
	out.SourceRevision = rev
	out.NextID = next
	out.SourceHash = migrationHash(raw)
	_, validation, err := ValidateMigrationSource(raw, next, rev, org, id)
	if err != nil {
		return out, err
	}
	out.BusinessHash = validation.BusinessHash
	out.Counts = validation.Counts
	return out, tx.Commit()
}

const migrationColumns = "run_id,organization_id,exam_id,converter_version,status,route_epoch,batch_size,source_revision,source_next_id,source_hash,business_hash,auxiliary_hash,counts,verified_hash,frozen_at"

func migrationReadStatus(ctx context.Context, q V2Querier, org, id int64, run string, lock bool) (MigrationStatus, error) {
	var out MigrationStatus
	var counts []byte
	var verified sql.NullString
	statement := "SELECT " + migrationColumns + " FROM exam_migration_runs_v2 WHERE organization_id=? AND exam_id=?"
	args := []any{org, id}
	if run != "" {
		statement += " AND run_id=?"
		args = append(args, run)
	} else {
		statement += " ORDER BY frozen_at DESC,run_id DESC LIMIT 1"
	}
	if lock {
		statement += " FOR UPDATE"
	}
	err := q.QueryRowContext(ctx, statement, args...).Scan(&out.RunID, &out.OrganizationID, &out.ExamID, &out.ConverterVersion, &out.Status, &out.RouteEpoch, &out.BatchSize, &out.SourceRevision, &out.SourceNextID, &out.SourceHash, &out.BusinessHash, &out.AuxiliaryHash, &counts, &verified, &out.FrozenAt)
	if err == sql.ErrNoRows {
		return out, Missing
	}
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(counts, &out.Counts); err != nil {
		return out, err
	}
	if verified.Valid {
		out.VerifiedHash = &verified.String
	}
	err = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM exam_migration_checkpoints_v2 WHERE run_id=?", out.RunID).Scan(&out.Checkpoints)
	return out, err
}
func (m *MigrationManager) Status(ctx context.Context, org, id int64) (MigrationStatus, error) {
	if err := migrationScope(org, id); err != nil {
		return MigrationStatus{}, err
	}
	return migrationReadStatus(ctx, m.DB, org, id, "", false)
}

func (m *MigrationManager) Freeze(ctx context.Context, org, id int64) (MigrationStatus, error) {
	var out MigrationStatus
	if err := migrationScope(org, id); err != nil {
		return out, err
	}
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	// Insert before locking the legacy document. Existing route-aware writers must
	// drain; writers that saw no route are drained by the catalog FOR UPDATE below.
	if _, err = tx.ExecContext(ctx, "INSERT INTO exam_storage_routes_v2(organization_id,exam_id,mode,active_storage) VALUES(?,?,'LEGACY','LEGACY') ON DUPLICATE KEY UPDATE exam_id=VALUES(exam_id)", org, id); err != nil {
		return out, err
	}
	var mode, owner string
	var epoch int64
	if err = tx.QueryRowContext(ctx, "SELECT mode,active_storage,epoch FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", org, id).Scan(&mode, &owner, &epoch); err != nil {
		return out, err
	}
	if owner != "LEGACY" {
		return out, Conflict("migration_already_activated")
	}
	if mode != "LEGACY" {
		out, err = migrationReadStatus(ctx, tx, org, id, "", true)
		if err != nil {
			return out, err
		}
		if out.RouteEpoch != epoch || out.ConverterVersion != MigrationConverterVersion {
			return out, Conflict("migration_run_mismatch")
		}
		return out, tx.Commit()
	}
	raw, next, rev, err := migrationSource(ctx, tx, org, id, true)
	if err != nil {
		return out, err
	}
	e, validation, err := ValidateMigrationSource(raw, next, rev, org, id)
	if err != nil {
		return out, err
	}
	var shadow int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM exam_headers_v2 WHERE organization_id=? AND exam_id=?", org, id).Scan(&shadow); err != nil {
		return out, err
	}
	if shadow != 0 {
		return out, Conflict("migration_orphan_shadow")
	}
	aux, err := migrationAuxHash(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	if err = SetV2Route(ctx, tx, org, id, "FROZEN"); err != nil {
		return out, err
	}
	epoch++
	out = MigrationStatus{RunID: UUID(), OrganizationID: org, ExamID: id, ConverterVersion: MigrationConverterVersion, Status: "FROZEN", RouteEpoch: epoch, BatchSize: m.size(), SourceRevision: rev, SourceNextID: next, SourceHash: migrationHash(raw), BusinessHash: validation.BusinessHash, AuxiliaryHash: aux, Counts: validation.Counts, FrozenAt: time.Now().UTC().Truncate(time.Microsecond)}
	counts, _ := json.Marshal(out.Counts)
	_, err = tx.ExecContext(ctx, "INSERT INTO exam_migration_runs_v2("+migrationColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", out.RunID, org, id, out.ConverterVersion, out.Status, epoch, out.BatchSize, rev, next, out.SourceHash, out.BusinessHash, aux, counts, nil, out.FrozenAt)
	if err != nil {
		return out, err
	}
	if err = migrationCaptureImports(ctx, tx, out); err != nil {
		return out, err
	}
	if err = migrationCaptureReceipts(ctx, tx, out, allDivisions(e)); err != nil {
		return out, err
	}
	return out, tx.Commit()
}

func migrationLocked(ctx context.Context, tx *sql.Tx, org, id int64, run string) (MigrationStatus, error) {
	var out MigrationStatus
	if err := migrationScope(org, id); err != nil {
		return out, err
	}
	if !validateKey(run) {
		return out, Bad("migration_run_required")
	}
	var mode, owner string
	var epoch int64
	err := tx.QueryRowContext(ctx, "SELECT mode,active_storage,epoch FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=? FOR UPDATE", org, id).Scan(&mode, &owner, &epoch)
	if err != nil {
		return out, err
	}
	out, err = migrationReadStatus(ctx, tx, org, id, run, true)
	if err != nil {
		return out, err
	}
	if out.ConverterVersion != MigrationConverterVersion {
		return out, Conflict("migration_converter_mismatch")
	}
	if out.Status == "ACTIVATED" && owner == "V2" && mode == "V2" && out.RouteEpoch == epoch {
		return out, nil
	}
	if out.Status == "ABORTED" && owner == "LEGACY" && mode == "LEGACY" && out.RouteEpoch == epoch {
		return out, nil
	}
	if owner != "LEGACY" || out.RouteEpoch != epoch || out.Status != mode || !oneOf(mode, "FROZEN", "COPYING", "VERIFIED") {
		return out, Conflict("migration_run_mismatch")
	}
	return out, nil
}
func migrationCheckSource(ctx context.Context, q V2Querier, s MigrationStatus) (*Exam, error) {
	raw, next, rev, err := migrationSource(ctx, q, s.OrganizationID, s.ExamID, false)
	if err != nil {
		return nil, err
	}
	if next != s.SourceNextID || rev != s.SourceRevision || migrationHash(raw) != s.SourceHash {
		return nil, Conflict("migration_source_changed")
	}
	e, v, err := ValidateMigrationSource(raw, next, rev, s.OrganizationID, s.ExamID)
	if err != nil {
		return nil, err
	}
	if v.BusinessHash != s.BusinessHash {
		return nil, Conflict("migration_source_changed")
	}
	aux, err := migrationAuxHash(ctx, q, s.OrganizationID, s.ExamID)
	if err != nil {
		return nil, err
	}
	if aux != s.AuxiliaryHash {
		return nil, Conflict("migration_auxiliary_changed")
	}
	return e, nil
}
func migrationTransition(ctx context.Context, tx *sql.Tx, s *MigrationStatus, status string) error {
	mode := status
	if status == "ACTIVATED" {
		mode = "V2"
	}
	if status == "ABORTED" {
		mode = "LEGACY"
	}
	if err := SetV2Route(ctx, tx, s.OrganizationID, s.ExamID, mode); err != nil {
		return err
	}
	s.RouteEpoch++
	s.Status = status
	_, err := tx.ExecContext(ctx, "UPDATE exam_migration_runs_v2 SET status=?,route_epoch=?,verified_hash=?,updated_at=UTC_TIMESTAMP(6) WHERE run_id=?", status, s.RouteEpoch, s.VerifiedHash, s.RunID)
	return err
}
func migrationSortedRows(rows v2Rows, table string) []v2Node {
	keys := make([]string, 0, len(rows[table]))
	for k := range rows[table] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	nodes := make([]v2Node, 0, len(keys))
	for _, k := range keys {
		nodes = append(nodes, rows[table][k])
	}
	return nodes
}
func migrationBatchHash(nodes []v2Node) string {
	hashes := []string{}
	for _, n := range nodes {
		hashes = append(hashes, n.Hash)
	}
	raw, _ := json.Marshal(hashes)
	return migrationHash(raw)
}
func migrationCheckpointExists(ctx context.Context, q V2Querier, cp MigrationCheckpoint) (bool, error) {
	var count int
	var hash string
	err := q.QueryRowContext(ctx, "SELECT row_count,batch_hash FROM exam_migration_checkpoints_v2 WHERE run_id=? AND phase=? AND batch_no=?", cp.RunID, cp.Phase, cp.Batch).Scan(&count, &hash)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if count != cp.Rows || hash != cp.Hash {
		return false, Conflict("migration_checkpoint_mismatch")
	}
	return true, nil
}
func migrationSaveCheckpoint(ctx context.Context, tx *sql.Tx, cp MigrationCheckpoint) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO exam_migration_checkpoints_v2(run_id,phase,batch_no,row_count,batch_hash) VALUES(?,?,?,?,?)", cp.RunID, cp.Phase, cp.Batch, cp.Rows, cp.Hash)
	return err
}

func (m *MigrationManager) Copy(ctx context.Context, org, id int64, run string) (MigrationStatus, error) {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer tx.Rollback()
	s, err := migrationLocked(ctx, tx, org, id, run)
	if err != nil {
		return s, err
	}
	if s.Status == "ACTIVATED" {
		return s, Conflict("migration_already_activated")
	}
	e, err := migrationCheckSource(ctx, tx, s)
	if err != nil {
		return s, err
	}
	rows, err := v2BuildRows(e)
	if err != nil {
		return s, err
	}
	if err = v2ValidateRows(rows); err != nil {
		return s, err
	}
	if s.Status == "FROZEN" {
		if err = migrationTransition(ctx, tx, &s, "COPYING"); err != nil {
			return s, err
		}
	}
	if s.Status != "COPYING" && s.Status != "VERIFIED" {
		return s, Conflict("migration_not_copying")
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO exam_id_blocks_v2(organization_id,exam_id,next_id) VALUES(?,?,?) ON DUPLICATE KEY UPDATE next_id=next_id", org, id, e.NextID)
	if err != nil {
		return s, err
	}
	if err = tx.Commit(); err != nil {
		return s, err
	}
	for _, table := range v2TableOrder {
		nodes := migrationSortedRows(rows, table)
		for start := 0; start < len(nodes); start += s.BatchSize {
			end := min(start+s.BatchSize, len(nodes))
			cp := MigrationCheckpoint{run, table, start / s.BatchSize, end - start, migrationBatchHash(nodes[start:end])}
			if err = m.copyBatch(ctx, s, cp, func(tx *sql.Tx) error { return v2UpsertNodes(ctx, tx, table, nodes[start:end]) }); err != nil {
				return s, err
			}
		}
	}
	if err = m.migrationCopyImports(ctx, s); err != nil {
		return s, err
	}
	return migrationReadStatus(ctx, m.DB, org, id, run, false)
}
func (m *MigrationManager) copyBatch(ctx context.Context, s MigrationStatus, cp MigrationCheckpoint, write func(*sql.Tx) error) error {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := migrationLocked(ctx, tx, s.OrganizationID, s.ExamID, s.RunID)
	if err != nil {
		return err
	}
	if current.Status == "ACTIVATED" {
		return Conflict("migration_already_activated")
	}
	// Frozen metadata is checked every batch; full source/auxiliary hashes are
	// checked before copying and again before verify/activation.
	var rev, next int64
	if err = tx.QueryRowContext(ctx, "SELECT revision,next_id FROM exams_catalog_v1 WHERE organization_id=? AND id=?", s.OrganizationID, s.ExamID).Scan(&rev, &next); err != nil {
		return err
	}
	if rev != s.SourceRevision || next != s.SourceNextID {
		return Conflict("migration_source_changed")
	}
	exists, err := migrationCheckpointExists(ctx, tx, cp)
	if err != nil {
		return err
	}
	if exists {
		return tx.Commit()
	}
	if current.Status != "COPYING" {
		return Conflict("migration_not_copying")
	}
	if err = write(tx); err != nil {
		return err
	}
	if err = migrationSaveCheckpoint(ctx, tx, cp); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if m.AfterBatch != nil {
		return m.AfterBatch(cp)
	}
	return nil
}

func (m *MigrationManager) Verify(ctx context.Context, org, id int64, run string) (MigrationStatus, error) {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer tx.Rollback()
	s, err := migrationLocked(ctx, tx, org, id, run)
	if err != nil {
		return s, err
	}
	if !oneOf(s.Status, "COPYING", "VERIFIED") {
		return s, Conflict("migration_not_copied")
	}
	if err = migrationVerify(ctx, tx, s); err != nil {
		return s, err
	}
	s.VerifiedHash = &s.BusinessHash
	if s.Status != "VERIFIED" {
		if err = migrationTransition(ctx, tx, &s, "VERIFIED"); err != nil {
			return s, err
		}
	}
	return s, tx.Commit()
}
func migrationVerify(ctx context.Context, tx *sql.Tx, s MigrationStatus) error {
	e, err := migrationCheckSource(ctx, tx, s)
	if err != nil {
		return err
	}
	expected, err := v2BuildRows(e)
	if err != nil {
		return err
	}
	if err = migrationVerifyRows(ctx, tx, s, expected); err != nil {
		return err
	}
	var next int64
	if err = tx.QueryRowContext(ctx, "SELECT next_id FROM exam_id_blocks_v2 WHERE organization_id=? AND exam_id=?", s.OrganizationID, s.ExamID).Scan(&next); err != nil {
		return err
	}
	if next != s.SourceNextID {
		return Conflict("migration_next_id_mismatch")
	}
	actual, err := LoadV2Snapshot(ctx, tx, s.OrganizationID, s.ExamID)
	if err != nil {
		return err
	}
	hash, err := MigrationBusinessHash(actual)
	if err != nil {
		return err
	}
	if hash != s.BusinessHash {
		return Conflict("migration_business_mismatch")
	}
	if err = migrationVerifyImports(ctx, tx, s); err != nil {
		return err
	}
	return migrationVerifyReceipts(ctx, tx, s)
}
func (m *MigrationManager) Activate(ctx context.Context, org, id int64, run string) (MigrationStatus, error) {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer tx.Rollback()
	s, err := migrationLocked(ctx, tx, org, id, run)
	if err != nil {
		return s, err
	}
	if s.Status == "ACTIVATED" {
		return s, tx.Commit()
	}
	if s.Status != "VERIFIED" || s.VerifiedHash == nil || *s.VerifiedHash != s.BusinessHash {
		return s, Conflict("migration_not_verified")
	}
	// Activation revalidates the frozen source and persisted shadows. It performs
	// no business commands, publishes no outbox events, and keeps receipt identity.
	if err = migrationVerify(ctx, tx, s); err != nil {
		return s, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE exams_imports_v1 i JOIN exam_migration_imports_v2 m ON m.session_id=i.id SET i.rows_json=? WHERE m.run_id=? AND m.already_normalized=0", importRowsV2Marker, run)
	if err != nil {
		return s, err
	}
	if err = migrationTransition(ctx, tx, &s, "ACTIVATED"); err != nil {
		return s, err
	}
	return s, tx.Commit()
}
func (m *MigrationManager) Abort(ctx context.Context, org, id int64, run string) (MigrationStatus, error) {
	tx, err := m.DB.BeginTx(ctx, nil)
	if err != nil {
		return MigrationStatus{}, err
	}
	defer tx.Rollback()
	s, err := migrationLocked(ctx, tx, org, id, run)
	if err != nil {
		return s, err
	}
	if s.Status == "ACTIVATED" {
		return s, Conflict("unsafe_storage_rollback")
	}
	if s.Status == "ABORTED" {
		return s, tx.Commit()
	}
	if _, err = migrationCheckSource(ctx, tx, s); err != nil {
		return s, err
	}
	if err = DeleteV2Snapshot(ctx, tx, org, id); err != nil {
		return s, err
	}
	for _, table := range []string{"exam_import_rows_v2", "exam_import_metadata_v2"} {
		if _, err = tx.ExecContext(ctx, "DELETE x FROM "+table+" x JOIN exam_migration_imports_v2 m ON m.session_id=x.session_id WHERE m.run_id=? AND m.already_normalized=0", run); err != nil {
			return s, err
		}
	}
	if err = migrationTransition(ctx, tx, &s, "ABORTED"); err != nil {
		return s, err
	}
	return s, tx.Commit()
}

func migrationScalar(v any) string {
	switch n := v.(type) {
	case nil:
		return "<null>"
	case []byte:
		return string(n)
	case time.Time:
		return n.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(n)
	}
}
func migrationVerifyRows(ctx context.Context, q V2Querier, s MigrationStatus, expected v2Rows) error {
	for _, table := range v2TableOrder {
		def := v2Tables[table]
		cols := append(append([]string{}, def.Keys...), def.Columns...)
		rows, err := q.QueryContext(ctx, "SELECT "+strings.Join(cols, ",")+",data,data_hash FROM "+table+" WHERE organization_id=? AND exam_id=?", s.OrganizationID, s.ExamID)
		if err != nil {
			return err
		}
		want := map[string]v2Node{}
		for _, n := range expected[table] {
			ks := []string{}
			for _, v := range n.Key {
				ks = append(ks, migrationScalar(v))
			}
			want[strings.Join(ks, "\x00")] = n
		}
		for rows.Next() {
			values := make([]any, len(cols))
			dest := make([]any, len(cols)+2)
			for i := range values {
				dest[i] = &values[i]
			}
			var raw []byte
			var storedHash string
			dest[len(cols)] = &raw
			dest[len(cols)+1] = &storedHash
			if err = rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			ks := []string{}
			for _, v := range values[:len(def.Keys)] {
				ks = append(ks, migrationScalar(v))
			}
			key := strings.Join(ks, "\x00")
			n, ok := want[key]
			if !ok {
				rows.Close()
				return Conflict("migration_unexpected_row")
			}
			for i, v := range n.Values {
				if migrationScalar(v) != migrationScalar(values[len(def.Keys)+i]) {
					rows.Close()
					return Conflict("migration_column_mismatch")
				}
			}
			got, er := migrationJSON(raw)
			if er != nil {
				rows.Close()
				return er
			}
			original, er := migrationJSON(n.Data)
			if er != nil {
				rows.Close()
				return er
			}
			if storedHash != n.Hash || !bytes.Equal(got, original) {
				rows.Close()
				return Conflict("migration_row_mismatch")
			}
			delete(want, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(want) > 0 {
			return Conflict("migration_missing_rows")
		}
	}
	return nil
}
