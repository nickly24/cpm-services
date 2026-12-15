package ratings

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"
)

// Exercise both real read paths on the same temporary MySQL tables. The NULL
// snapshot makes legacy freshness deterministic without contacting any service.
func TestReportMySQLFullPublication(t *testing.T) {
	dsn := os.Getenv("CPM_RATINGS_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("dedicated local MySQL not supplied")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil || cfg.Net != "tcp" || host != "127.0.0.1" || cfg.DBName != "cpm_dev" {
		t.Fatal("only loopback cpm_dev is allowed")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TEMPORARY TABLE ratings_scopes_v1(organization_id BIGINT, division_id BIGINT, published_job_id CHAR(36))")
	exec(`CREATE TEMPORARY TABLE ratings_jobs_v1(
		id CHAR(36), organization_id BIGINT, division_id BIGINT, revision BIGINT, status VARCHAR(32),
		date_from DATE, date_to DATE, as_of DATETIME(6), created_by BIGINT, total_count INT, processed_count INT,
		error_code VARCHAR(100), attempts INT, created_at DATETIME(6), completed_at DATETIME(6),
		snapshot JSON, source_hash CHAR(64), lease_token CHAR(36))`)
	exec("CREATE TEMPORARY TABLE ratings_items_v1(job_id CHAR(36), account_id BIGINT, status VARCHAR(16), profile JSON, output JSON, PRIMARY KEY(job_id, account_id))")
	const count = 420
	j := fixtureJob()
	exec("INSERT INTO ratings_scopes_v1 VALUES(?,?,?)", j.OrganizationID, j.DivisionID, j.ID)
	exec("INSERT INTO ratings_jobs_v1 VALUES(?,?,?,?,'completed',?,?,?,99,?,?,'',0,NOW(6),NOW(6),NULL,NULL,NULL)",
		j.ID, j.OrganizationID, j.DivisionID, j.Revision, j.DateFrom, j.DateTo, j.AsOf, count, count)
	for i := 1; i <= count; i++ {
		account, output := reportMySQLRow(t, j, i)
		exec("INSERT INTO ratings_items_v1 VALUES(?,?,'ready',?,?)", j.ID, i, account, output)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Store: &Store{DB: db}}
	actor := Actor{Role: "admin", OrganizationAdmin: true, OrganizationID: j.OrganizationID}
	read := func(label, query string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/report?"+query, nil)
		start := time.Now()
		srv.report(w, r, actor, j.DivisionID)
		elapsed := time.Since(start)
		if w.Code != 200 {
			t.Fatalf("%s: HTTP %d", label, w.Code)
		}
		var compressed bytes.Buffer
		gz, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gz.Write(w.Body.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: handler %s, JSON %d bytes, gzip %d bytes", label, elapsed, w.Body.Len(), compressed.Len())
		return w.Body.Bytes()
	}
	compact := read("compact first", "view=compact")
	if !bytes.Equal(compact, read("compact repeat", "view=compact&version="+j.ID)) {
		t.Fatal("latest and pinned requests for the same publication differ")
	}
	// A warm entry must not bypass authorization or the completed-job scope.
	for _, check := range []struct {
		who      Actor
		division int64
		status   int
	}{
		{Actor{Role: "student", OrganizationID: j.OrganizationID}, j.DivisionID, 403},
		{Actor{Role: "admin", OrganizationAdmin: true, OrganizationID: j.OrganizationID + 1}, j.DivisionID, 404},
		{actor, j.DivisionID + 1, 404},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/report?view=compact&version="+j.ID, nil)
		srv.report(w, r, check.who, check.division)
		if w.Code != check.status || bytes.Contains(w.Body.Bytes(), []byte(`"students"`)) {
			t.Fatalf("unexpected cached report access: HTTP %d, want %d", w.Code, check.status)
		}
	}
	legacy := read("legacy", "version="+j.ID)
	if len(compact) >= len(legacy)/2 {
		t.Fatalf("expected shared metadata, compact=%d legacy=%d", len(compact), len(legacy))
	}

	type object = map[string]any
	type envelope struct {
		Status bool
		Data   struct {
			Period, Publication, Freshness object
			Columns                        map[string][]object
			Students                       []object
		}
	}
	var current, original envelope
	if err := json.Unmarshal(compact, &current); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(legacy, &original); err != nil {
		t.Fatal(err)
	}
	got, want := current.Data, original.Data
	if !current.Status || !original.Status || len(got.Students) != count || len(want.Students) != count ||
		got.Freshness != nil || want.Freshness["reason"] != "source_snapshot_invalid" ||
		got.Publication["version_id"] != j.ID || got.Publication["revision"] != float64(j.Revision) ||
		got.Publication["as_of"] != j.AsOf.Format(time.RFC3339Nano) ||
		got.Publication["date_from"] != want.Period["date_from"] || got.Publication["date_to"] != want.Period["date_to"] {
		t.Fatal("publication metadata or row count changed")
	}
	// Expand the public wire format independently, including details needed
	// for XLSX, and compare every field of every student in rank order.
	fields := map[string][]string{
		"homework": {"score", "status", "date_pass"},
		"tests":    {"score", "calculation_status"},
		"exams":    {"score", "status", "attempt_no", "has_appeal", "missing_result", "legacy_entry_id"},
	}
	for i, row := range got.Students {
		for kind, keys := range fields {
			cells := row["rating"].(object)[kind].(object)["details"].([]any)
			for n, raw := range cells {
				cell := raw.([]any)
				column := cell[0].(float64)
				if column < 0 || column >= float64(len(got.Columns[kind])) || float64(int(column)) != column || len(cell) > len(keys)+1 {
					t.Fatalf("invalid %s tuple at row %d, cell %d", kind, i, n)
				}
				detail := maps.Clone(got.Columns[kind][int(column)])
				for k, value := range cell[1:] {
					detail[keys[k]] = value
				}
				cells[n] = detail
			}
		}
		if !reflect.DeepEqual(row, want.Students[i]) {
			t.Fatalf("round trip changed published row %d", i+1)
		}
	}
}

func reportMySQLRow(t *testing.T, j Job, id int) ([]byte, []byte) {
	t.Helper()
	type object = map[string]any
	encode := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	group, school := fmt.Sprintf("Группа %d", id%7), fmt.Sprintf("Школа %d", id%23)
	p := Account{AccountID: int64(id), ProfileID: int64(1000 + id), FullName: fmt.Sprintf("Ученик %03d", id),
		Class: encode(8 + id%4), GroupName: &group, SchoolName: &school, IsActive: true}
	r := readyResult(j, p.AccountID)
	r.InputHash = hash(p)
	score := func(n int) float64 { return float64((id*751+n*367)%10001) / 100 }
	*r.Final = score(0)
	var hw, tests, exams []object
	for n := 1; n <= 40; n++ {
		h := object{"homework_id": n, "name": fmt.Sprintf("Задание №%d. Основы права", n), "deadline": "2026-10-31",
			"score": score(n), "status": "Сдано", "date_pass": j.AsOf.Add(time.Duration(id*n) * time.Minute)}
		if (id+n)%5 == 0 {
			h["score"], h["status"], h["date_pass"] = 0, "Не сдано", nil
		}
		hw = append(hw, h)
	}
	for n := range 76 {
		test := object{"test_id": fmt.Sprintf("%024x", n/2+1), "source": []string{"internal", "external"}[n%2],
			"title": fmt.Sprintf("Тест %d. Гражданское право", n), "direction": "Право", "score": score(n + 41), "calculation_status": "ready"}
		switch (id + n) % 9 {
		case 0:
			test["score"], test["calculation_status"] = 0, "missing"
		case 1:
			test["score"] = 0
		case 2:
			delete(test, "calculation_status")
		}
		tests = append(tests, test)
	}
	for n := range 4 {
		exam := object{"exam_id": fmt.Sprint(n + 1), "exam_name": "Экзамен", "exam_date": "2026-10-12", "exam_type": "classic",
			"direction_id": 1, "score": score(n + 117), "status": "Сдан", "attempt_no": 1 + id%2, "has_appeal": id%3 == 0, "missing_result": false}
		if n == 0 {
			exam["attempt_no"], exam["direction_id"], exam["has_appeal"] = nil, nil, false
			exam["status"], exam["score"], exam["missing_result"] = "Не сдавал", 0, true
		}
		if n > 1 {
			exam["exam_id"] = "archived"
			exam["legacy_entry_id"] = fmt.Sprintf("legacy:%024x:%d", id, n)
		}
		exams = append(exams, exam)
	}
	r.Homework = encode(object{"rating": score(5), "details": hw})
	r.Tests = encode(object{"rating": score(6), "directions": object{"Право": score(6)}, "details": tests})
	r.Exams = encode(object{"rating": score(7), "details": exams})
	return encode(p), encode(r)
}
