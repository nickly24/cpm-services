package exams

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestV2SQLAdminPagesMatchLegacyAndBoundHistory(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.start(t)
	f.consensus(t, 1)
	f.next(t)
	f.consensus(t, 1)
	d := f.e.Divisions[1]
	base := d.Attempts[0]
	for i := 0; i < 240; i++ {
		person := Member{AccountID: int64(10000 + i), FullName: fmt.Sprintf("Student %03d", i), Login: fmt.Sprintf("student_%03d", i), Role: "student", Active: true}
		cm := Commission{ID: f.e.Alloc(), Name: fmt.Sprintf("Commission %03d", i), Revision: 1, Members: []Member{f.p.Members[21]}}
		d.Commissions = append(d.Commissions, cm)
		for n := 1; n <= 2; n++ {
			as := Assignment{ID: f.e.Alloc(), Student: person, CommissionID: cm.ID, CommissionName: cm.Name, Members: cm.Members, AttemptNo: n, HistoryGeneration: 1, Revision: 1}
			if n == 2 {
				as.Members = []Member{f.p.Members[22]}
			}
			d.Assignments = append(d.Assignments, as)
			at := base
			at.ID = f.e.Alloc()
			at.Student = person
			at.AssignmentID = as.ID
			at.Members = as.Members
			at.AttemptNo = n
			if n == 2 {
				at.CalculatedGrade = 0
				at.RawHalf = 0
				at.RoundedTotal = 0
				if i%3 == 0 {
					at.Status = "in_progress"
					at.CompletedAt = nil
				}
			}
			if n == 1 {
				at.Appeals = []Appeal{{ID: f.e.Alloc(), Grade: 4, PreviousGrade: 5, ActorID: f.admin.AccountID, At: f.p.Now}}
			}
			d.Attempts = append(d.Attempts, at)
		}
	}
	// Large history is intentionally excluded from list DTOs; only its last grade
	// and existence are relevant. The original domain remains the parity oracle.
	for i := 0; i < 600; i++ {
		d.Attempts[1].Appeals = append(d.Attempts[1].Appeals, Appeal{ID: f.e.Alloc(), Grade: i % 6, At: f.p.Now})
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	check := func(actor Actor, op string, query map[string]string) {
		t.Helper()
		p := f.p
		p.Query = query
		p.StudentID = 0
		p.AssignmentID = 0
		p.AttemptID = 0
		want, err := Query(f.e, actor, op, p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := v2AdminPage(context.Background(), db, op, actor, p, f.e.ID)
		if err != nil {
			t.Fatalf("%s %v: %v", op, query, err)
		}
		strip := func(v any) []byte {
			raw, _ := json.Marshal(v)
			var page map[string]any
			_ = json.Unmarshal(raw, &page)
			for _, item := range page["items"].([]any) {
				row := item.(map[string]any)
				delete(row, "appeals")
				if r, ok := row["result"].(map[string]any); ok {
					delete(r, "appeals")
				}
			}
			raw, _ = json.Marshal(page)
			return raw
		}
		w, g := strip(want), strip(got)
		if string(w) != string(g) {
			t.Fatalf("%s %v parity mismatch\nwant %s\ngot %s", op, query, w, g)
		}
		if strings.Contains(string(g), "question_text") || strings.Contains(string(g), "new_grade") {
			t.Fatalf("%s leaked rich history", op)
		}
	}
	for _, op := range []string{"commissions", "attempts", "results"} {
		for _, query := range []map[string]string{{"limit": "25", "offset": "200"}, {"limit": "1", "offset": "9999"}, {"q": "Student 0", "limit": "7"}, {"q": "First", "limit": "10"}} {
			check(f.admin, op, query)
		}
	}
	for _, query := range []map[string]string{{"grade": "0", "limit": "25"}, {"grade": "4", "has_appeal": "true", "limit": "25"}, {"has_appeal": "false", "limit": "25"}, {"completed_only": "true", "limit": "25"}} {
		check(f.admin, "results", query)
		check(f.x1, "results", query)
		check(f.x2, "results", query)
	}
	check(f.x1, "attempts", map[string]string{"attempt_no": "1", "status": "completed", "limit": "25", "offset": "100"})
	check(f.student, "results", map[string]string{"limit": "10"})
	for _, op := range []string{"commissions", "attempts"} {
		if _, err = v2AdminPage(context.Background(), db, op, f.student, Params{DivisionID: 1, Query: map[string]string{}}, f.e.ID); err != Denied {
			t.Fatalf("student %s: %v", op, err)
		}
	}
	t.Log("241 commissions, 481 attempts, retake grade zero, role visibility, offsets, search and 600-entry appeal history: SQL/domain parity passed")
}

func TestV2SQLOutsidePagesMatchLegacy(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.e.Kind = "outside_lms"
	d := f.e.Divisions[1]
	for i := 0; i < 260; i++ {
		d.Outside = append(d.Outside, OutsideResult{ID: f.e.Alloc(), Student: Member{AccountID: int64(10000 + i), FullName: fmt.Sprintf("Student %03d", 259-i), Login: fmt.Sprintf("login%03d", i)}, Points: json.Number(fmt.Sprintf("%d.25", i%17)), Grade: i % 6, Revision: int64(i%5 + 1)})
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, sort := range []string{"", "grade_desc", "points_desc", "updated_desc", "created_desc", "name_asc"} {
		p := f.p
		p.Query = map[string]string{"sort": sort, "limit": "25", "offset": "200"}
		want, err := Query(f.e, f.admin, "results", p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := v2AdminPage(context.Background(), db, "results", f.admin, p, f.e.ID)
		if err != nil {
			t.Fatal(err)
		}
		w, _ := json.Marshal(want)
		g, _ := json.Marshal(got)
		if string(w) != string(g) {
			t.Fatalf("sort %s differs\n%s\n%s", sort, w, g)
		}
	}
}
