package ratings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// Only viewJobs actors have access to a whole report. Always resolve the
// completed job under the current tenant, even on cache hits. In particular
// "latest" is a pointer, never a cache key.
func (s *Server) compactReport(w http.ResponseWriter, r *http.Request, a Actor, division int64) {
	tx, err := s.Store.DB.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback()
	job, err := s.publication(r, tx, a, division, false)
	if err != nil {
		fail(w, err)
		return
	}
	// Committed jobs and their rows are immutable. Never hold a connection
	// during cache waits, serialization, or the actual response transfer.
	if err = tx.Commit(); err != nil {
		fail(w, err)
		return
	}
	if job.ID == "" {
		reply(w, 200, map[string]any{"publication": nil, "columns": emptyColumns(), "students": []publishedRow{}})
		return
	}
	body, err := s.Store.reportBytes(r.Context(), job)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Store) warmReport(parent context.Context, j Job) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if _, err := s.reportBytes(ctx, j); err != nil && parent.Err() == nil {
		slog.Warn("ratings report warm-up failed", "reason", errorName(err))
	}
}

func (s *Store) reportBytes(ctx context.Context, j Job) ([]byte, error) {
	key := reportKey{j.OrganizationID, j.DivisionID, j.ID, j.Revision}
	return s.reports.get(ctx, key, func() ([]byte, error) { return s.buildReport(ctx, j) })
}

type homeworkColumn struct {
	ID       int64  `json:"homework_id"`
	Name     string `json:"name"`
	Deadline string `json:"deadline"`
}
type testColumn struct {
	ID        string `json:"test_id"`
	Title     string `json:"title"`
	Direction string `json:"direction"`
	Source    string `json:"source"`
}
type examColumn struct {
	ID          string          `json:"exam_id"`
	Name        string          `json:"exam_name"`
	Date        string          `json:"exam_date"`
	Type        string          `json:"exam_type"`
	DirectionID json.RawMessage `json:"direction_id"`
}

type reportColumns struct {
	Homework []homeworkColumn `json:"homework"`
	Tests    []testColumn     `json:"tests"`
	Exams    []examColumn     `json:"exams"`
}

func emptyColumns() reportColumns {
	return reportColumns{[]homeworkColumn{}, []testColumn{}, []examColumn{}}
}

// Key by the complete header, not just a work ID. Historical results may
// differ in individual metadata. Retain cell order and absent optional fields.
func columnIndex[K comparable, T any](indexes map[K]int, list *[]T, key K, value T) int {
	if i, ok := indexes[key]; ok {
		return i
	}
	i := len(*list)
	indexes[key] = i
	*list = append(*list, value)
	return i
}

type reportBuilder struct {
	columns  reportColumns
	homework map[homeworkColumn]int
	tests    map[testColumn]int
	exams    map[examColumnKey]int
}
type examColumnKey struct{ ID, Name, Date, Type, Direction string }

func newReportBuilder() *reportBuilder {
	return &reportBuilder{columns: emptyColumns(), homework: make(map[homeworkColumn]int), tests: make(map[testColumn]int), exams: make(map[examColumnKey]int)}
}

func (b *reportBuilder) homeworkCell(d homeworkDetail) []any {
	header := homeworkColumn{*d.ID, *d.Name, *d.Deadline}
	i := columnIndex(b.homework, &b.columns.Homework, header, header)
	return []any{i, *d.Score, *d.Status, d.DatePass}
}

func (b *reportBuilder) testCell(d testDetail) []any {
	header := testColumn{*d.ID, *d.Title, *d.Direction, *d.Source}
	i := columnIndex(b.tests, &b.columns.Tests, header, header)
	cell := []any{i, *d.Score}
	if len(d.Status) > 0 {
		cell = append(cell, d.Status)
	}
	return cell
}

func (b *reportBuilder) examCell(d examDetail) []any {
	key := examColumnKey{*d.ID, *d.Name, *d.Date, *d.Type, string(d.DirectionID)}
	i := columnIndex(b.exams, &b.columns.Exams, key, examColumn{*d.ID, *d.Name, *d.Date, *d.Type, d.DirectionID})
	cell := []any{i, *d.Score, *d.Status, d.AttemptNo, *d.HasAppeal, *d.MissingResult}
	if d.LegacyEntryID != nil {
		cell = append(cell, *d.LegacyEntryID)
	}
	return cell
}

// MySQL JSON columns already guarantee unique object keys and a single
// complete JSON value. Decode a component once, sharing all detail validators
// with the strict callback path, which also checks untrusted JSON syntax.
func compactComponent[T interface{ identity() (string, bool) }](raw *json.RawMessage, tests bool, encode func(T) []any) error {
	var in struct {
		Rating     *float64        `json:"rating"`
		Details    []T             `json:"details"`
		Directions json.RawMessage `json:"directions"`
	}
	dec := json.NewDecoder(bytes.NewReader(*raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || !validResultNumber(in.Rating) || in.Details == nil {
		return unavailable
	}
	values := make([][]any, len(in.Details))
	seen := make(map[string]bool, len(values))
	for index, d := range in.Details {
		k, valid := d.identity()
		if !valid || seen[k] {
			return unavailable
		}
		seen[k] = true
		values[index] = encode(d)
	}
	out := map[string]any{"rating": *in.Rating, "details": values}
	if tests {
		var directions map[string]*float64
		if json.Unmarshal(in.Directions, &directions) != nil || directions == nil {
			return unavailable
		}
		for _, score := range directions {
			if !validResultNumber(score) {
				return unavailable
			}
		}
		// Preserve the original order of the direction columns.
		out["directions"] = in.Directions
	}
	buf, err := json.Marshal(out)
	if err != nil {
		return err
	}
	*raw = buf
	return nil
}

func (b *reportBuilder) compactRow(j Job, row *publishedRow) error {
	r := &row.Result
	if row.Account.AccountID <= 0 || row.Account.AccountID != r.AccountID || r.OrganizationID != j.OrganizationID ||
		r.DivisionID != j.DivisionID || r.JobID != j.ID || r.Revision != j.Revision || r.Status != "ready" ||
		!validResultNumber(r.Final) || !resultErrorCode.MatchString(r.ErrorCode) {
		return unavailable
	}
	if err := compactComponent(&r.Homework, false, b.homeworkCell); err != nil {
		return err
	}
	if err := compactComponent(&r.Tests, true, b.testCell); err != nil {
		return err
	}
	return compactComponent(&r.Exams, false, b.examCell)
}

func (s *Store) buildReport(ctx context.Context, j Job) ([]byte, error) {
	cursor, err := s.DB.QueryContext(ctx, "SELECT profile,output FROM ratings_items_v1 WHERE job_id=? AND status='ready' ORDER BY account_id", j.ID)
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	b := newReportBuilder()
	students := []publishedRow{}
	for cursor.Next() {
		var p, o sql.RawBytes
		if err := cursor.Scan(&p, &o); err != nil {
			return nil, err
		}
		var row publishedRow
		if json.Unmarshal(p, &row.Account) != nil || json.Unmarshal(o, &row.Result) != nil {
			return nil, unavailable
		}
		if err := b.compactRow(j, &row); err != nil {
			return nil, err
		}
		students = append(students, row)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	if len(students) != j.Total {
		return nil, unavailable
	}
	rankRows(students)
	publication := map[string]any{"version_id": j.ID, "revision": j.Revision, "date_from": j.DateFrom, "date_to": j.DateTo, "as_of": j.AsOf}
	data := map[string]any{"publication": publication, "columns": b.columns, "students": students}
	return json.Marshal(map[string]any{"status": true, "data": data})
}
