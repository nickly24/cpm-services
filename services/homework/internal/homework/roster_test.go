package homework

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestRosterBoundsAndRoles(t *testing.T) {
	for _, query := range []string{
		"view=other", "view=summary&view=compact", "view=compact&after=9", "view=compact&offset=-1",
		"view=compact&limit=201", "view=compact&limit=0", "view=summary&limit=1", "view=summary&offset=0",
		"offset=20", "group_id=-1", "status=graded", "status=all&status=overdue",
	} {
		if _, err := parseRoster(httptest.NewRequest("GET", "/?"+query, nil)); asError(err).Code != 400 {
			t.Errorf("invalid request accepted: %q", query)
		}
	}
	for _, role := range []string{"student", "staff_admin", "supervisor"} {
		for _, query := range []string{"", "view=summary", "view=compact"} {
			_, _, err := (&Server{}).assignmentStudents(httptest.NewRequest("GET", "/?"+query, nil), Actor{Role: role}, 1, References{})
			if err != denied {
				t.Fatalf("%s had journal access: %v", role, err)
			}
		}
	}
}

func TestRosterMembershipAndPagination(t *testing.T) {
	g1, g2 := int64(1), int64(2)
	ref := References{Members: []Member{
		{AccountID: 90, Role: "student", FullName: "Тест 3", GroupID: &g2},
		{AccountID: 48, Role: "student", FullName: "Тест 2", GroupID: &g1},
		{AccountID: 16, Role: "student", FullName: "Тест 1", GroupID: &g1},
		{AccountID: 17, Role: "student", FullName: "Другой", GroupID: &g1},
		{AccountID: 20, Role: "staff_admin", FullName: "Тест", GroupID: &g1},
	}}
	a := Actor{Role: "proctor", GroupID: &g1}
	for _, query := range []string{"view=compact&limit=1&offset=1&search=ТЕСТ", "limit=1&after=16&search=ТЕСТ"} {
		q, err := parseRoster(httptest.NewRequest("GET", "/?"+query, nil))
		if err != nil {
			t.Fatal(err)
		}
		members := q.members(a, ref)
		page, more := q.page(members)
		if len(members) != 2 || len(page) != 1 || page[0].AccountID != 48 || more {
			t.Fatal("incorrect scope, order or pagination")
		}
		q.group = g2
		if len(q.members(a, ref)) != 0 {
			t.Fatal("proctor saw another group")
		}
	}
	q := rosterQuery{offset: int(^uint(0) >> 1), limit: 200}
	if page, more := q.page(ref.Members); more || len(page) != 0 {
		t.Fatal("large offset did not return an empty page")
	}
}

func TestRosterPrivateDrafts(t *testing.T) {
	for _, state := range []string{"none", "uploading", "processing", "draft", "submitted", "in_review", "graded", "revision_requested"} {
		sub := map[string]any{"state": state}
		visible := state == "submitted" || state == "in_review" || state == "graded" || state == "revision_requested"
		if visibleSubmission(Actor{Role: "staff_admin"}, sub) != visible || !visibleSubmission(Actor{Role: "student"}, sub) {
			t.Errorf("incorrect visibility for %s", state)
		}
	}
}

// Optional real MySQL regression. All fixtures are connection-local, with no
// migrations or writes to persistent tables, and the DSN must be local.
func openHomeworkTestDB(t *testing.T) *sql.DB {
	t.Helper()
	path := os.Getenv("HOMEWORK_ROSTER_TEST_DSN_FILE")
	if path == "" {
		t.Skip("set HOMEWORK_ROSTER_TEST_DSN_FILE for a disposable local MySQL database")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(b)))
	if err != nil || cfg.Net != "tcp" || !strings.HasPrefix(cfg.Addr, "127.0.0.1:") || cfg.DBName != "homework_qa" {
		t.Fatal("expected local homework_qa")
	}
	cfg.ParseTime = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

func TestRosterMySQL(t *testing.T) {
	db := openHomeworkTestDB(t)
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{
		"hw_types(id BIGINT PRIMARY KEY,name TEXT)",
		"hw_assignments(id BIGINT PRIMARY KEY,organization_id BIGINT,division_id BIGINT,type_id BIGINT,name TEXT,deadline DATE,published BOOLEAN,deleted_at DATETIME)",
		"hw_results(id BIGINT PRIMARY KEY,assignment_id BIGINT, account_id BIGINT, status BOOLEAN, result INT, date_pass DATE, UNIQUE(assignment_id,account_id))",
		"hw_submissions(id BIGINT PRIMARY KEY,assignment_id BIGINT,account_id BIGINT,state TEXT,submitted_at_utc DATETIME,revision_count INT,revision_comment TEXT,reviewer_account_id BIGINT,current_file_id BIGINT,draft_file_id BIGINT, UNIQUE(assignment_id,account_id))",
		"hw_files(id BIGINT PRIMARY KEY,submission_id BIGINT,size_bytes BIGINT,page_count INT,created_at DATETIME)",
		"hw_jobs(submission_id BIGINT,status TEXT,created_at DATETIME)",
		"application_settings(setting_key VARCHAR(255) PRIMARY KEY,setting_value TEXT)",
	} {
		exec("CREATE TEMPORARY TABLE " + table)
	}
	exec("INSERT INTO hw_types VALUES(1,'Type')")
	exec("INSERT INTO hw_assignments VALUES(3,1,2,1,'Assignment','2020-01-01',1,NULL),(4,1,2,1,'Future','2099-01-01',1,NULL)")
	exec("INSERT INTO hw_files VALUES(3,3,1234,3,'2020-01-02')")
	g1, g2 := int64(1), int64(2)
	ref := References{Members: []Member{{AccountID: 999, Role: "staff_admin", FullName: "Reviewer"}}}
	grades := []string{"(999,3,999,1,100,'2020-01-02')", "(1000,3,1000,1,100,'2020-01-02')"} // non-student and non-member
	var subs []string
	for i := 1; i <= 425; i++ {
		group := &g1
		if i > 10 {
			group = &g2
		}
		ref.Members = append(ref.Members, Member{AccountID: int64(i), Role: "student", FullName: fmt.Sprintf("Ученик %03d", i), GroupID: group})
		switch i % 5 {
		case 0:
			grades = append(grades, fmt.Sprintf("(%d,3,%d,1,90,'2020-01-02')", i, i))
		case 1:
			grades = append(grades, fmt.Sprintf("(%d,3,%d,1,75,'2020-01-02')", i, i))
		case 2:
			grades = append(grades, fmt.Sprintf("(%d,3,%d,0,NULL,NULL)", i, i))
		case 3:
			subs = append(subs, fmt.Sprintf("(%d,3,%d,'in_review','2020-01-02',0,'',999,%s,NULL)", i, i, map[bool]string{true: "3", false: "NULL"}[i == 3]))
		case 4:
			subs = append(subs, fmt.Sprintf("(%d,3,%d,'draft',NULL,0,'private',NULL,NULL,100)", i, i))
		}
	}
	exec("INSERT INTO hw_results VALUES " + strings.Join(grades, ","))
	exec("INSERT INTO hw_submissions VALUES " + strings.Join(subs, ","))
	s := &Server{DB: db}
	a := Actor{Role: "staff_admin", OrganizationID: 1, Permissions: map[string]Permission{"assignments": {View: true}}}
	request := func(id, query string) map[string]any {
		t.Helper()
		r := httptest.NewRequest("GET", "/?"+query, nil)
		r.SetPathValue("assignment", id)
		start := time.Now()
		data, code, err := s.assignmentStudents(r, a, 2, ref)
		if err != nil || code != 200 {
			t.Fatalf("%s: code=%d err=%v", query, code, err)
		}
		body, err := json.Marshal(data)
		if err != nil || strings.Contains(string(body), "private") {
			t.Fatal("invalid or private response")
		}
		t.Logf("%s %s: %d bytes, %v", id, query, len(body), time.Since(start))
		return data.(map[string]any)
	}
	for _, c := range []struct {
		id, query                          string
		total, submitted, pending, overdue int
		average                            any
	}{
		{"3", "", 425, 170, 0, 255, 82.5},
		{"4", "", 425, 0, 425, 0, nil},
		{"3", "&group_id=1", 10, 4, 0, 6, 82.5},
		{"3", "&status=not_started", 170, 0, 0, 170, nil},
		{"3", "&status=in_progress", 0, 0, 0, 0, nil},
		{"3", "&status=submitted", 170, 170, 0, 0, 82.5},
		{"3", "&status=overdue", 255, 0, 0, 255, nil},
	} {
		response := request(c.id, "view=summary"+c.query)
		stats := response["analytics"].(map[string]any)
		if len(response) != 2 || stats["total_students"] != c.total || stats["submitted"] != c.submitted || stats["in_progress"] != c.pending || stats["overdue"] != c.overdue || stats["average_score"] != c.average {
			t.Fatalf("incorrect summary: %v", stats)
		}
	}
	for _, c := range []struct {
		query         string
		total, length int
		first         int64
		more          bool
	}{
		{"offset=0", 425, 10, 1, true},
		{"offset=420", 425, 5, 421, false},
		{"offset=430", 425, 0, 0, false},
		{"offset=10&status=submitted", 170, 10, 26, true},
		{"offset=0&status=in_progress", 0, 0, 0, false},
		{"offset=0&status=overdue", 255, 10, 2, true},
		{"offset=0&status=not_started", 170, 10, 3, true},
		{"offset=0&search=УЧЕНИК+42", 6, 6, 420, false},
	} {
		response := request("3", "view=compact&limit=10&"+c.query)
		rows := response["items"].([]map[string]any)
		if response["total"] != c.total || len(rows) != c.length || response["has_more"] != c.more || len(rows) > 0 && rows[0]["account_id"] != c.first {
			t.Fatalf("incorrect page: %s %v", c.query, response)
		}
		if c.query == "offset=0" && (rows[2]["submission_state"] != "in_review" || rows[3]["submission_state"] != "none" || rows[0]["workspace"] != nil || num(rows[0]["legacy_result"].(map[string]any)["result"]) != 75) {
			t.Fatal("compact projection lost grade or privacy")
		}
	}
	legacy := request("3", "limit=200")
	if legacy["total"] != 425 || legacy["next_cursor"] != int64(200) || legacy["has_more"] != true {
		t.Fatal("legacy pagination")
	}
	r := httptest.NewRequest("GET", "/", nil)
	h, err := s.assignment(r.Context(), db, a, 2, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range legacy["items"].([]map[string]any)[:5] {
		one, err := s.workspaceData(r, a, 2, ref, h, row["account_id"].(int64))
		if err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(one)
		got, _ := json.Marshal(row["workspace"])
		if string(want) != string(got) {
			t.Fatalf("workspace parity: got %s, want %s", got, want)
		}
	}
	a = Actor{Role: "proctor", OrganizationID: 1, GroupID: &g1}
	if request("3", "view=summary")["analytics"].(map[string]any)["submitted"] != 4 || request("3", "view=compact&group_id=2")["total"] != 0 {
		t.Fatal("proctor scope mismatch")
	}
}
