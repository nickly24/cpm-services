package homework

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestAdminCatalogAccessAndPagination(t *testing.T) {
	s := new(Server)
	req := httptest.NewRequest("GET", "/?view=admin&page=1", nil)
	for _, a := range []Actor{{Role: "student"}, {Role: "proctor"}, {Role: "staff_admin"}} {
		if _, _, err := s.assignments(req, a, 2, References{}); err != denied {
			t.Fatalf("unexpected access for %s: %v", a.Role, err)
		}
	}
	for _, q := range []string{"page=0", "page=1&after=5", "page=1&status=undone", "page=1&limit=101", "page=1&page=2", "page=1&view=admin"} {
		r := httptest.NewRequest("GET", "/?view=admin&"+q, nil)
		if _, _, err := s.assignments(r, Actor{OrganizationAdmin: true}, 2, References{}); err == nil || asError(err).Code != 400 {
			t.Fatalf("expected invalid page: %s", q)
		}
	}
	// Student-only tabs and admin publication filters cannot be interchanged.
	if _, err := parseCatalogPage(httptest.NewRequest("GET", "/?page=1&status=active", nil), studentStatusSQL); err == nil {
		t.Fatal("student accepted staff filter")
	}
}

func TestAdminCatalogMySQL(t *testing.T) {
	db := openHomeworkTestDB(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TEMPORARY TABLE hw_types(id BIGINT,organization_id BIGINT,division_id BIGINT,name VARCHAR(100)) DEFAULT CHARSET=utf8mb4")
	exec("CREATE TEMPORARY TABLE hw_assignments(id BIGINT PRIMARY KEY,organization_id BIGINT,division_id BIGINT,type_id BIGINT,name VARCHAR(200),published BOOLEAN,deadline DATE,deleted_at DATETIME,created_at DATETIME) DEFAULT CHARSET=utf8mb4")
	exec("INSERT INTO hw_types VALUES (1,1,2,'Право'),(2,1,2,'Химия'),(3,1,3,'Право')")
	today := time.Now().In(moscow).Format(time.DateOnly)
	exec(`INSERT INTO hw_assignments VALUES (1,1,2,1,'Тема %_',1,?,NULL,NOW()),(2,1,2,1,'Тема 42',1,'2020-01-01',NULL,NOW()),(3,1,2,2,'Тема 43',0,?,NULL,NOW()),(4,1,2,1,'Удалено',1,?,NOW(),NOW()),(5,1,3,3,'Чужое',1,?,NULL,NOW())`, today, today, today, today)
	s := Server{DB: db}
	a := Actor{OrganizationID: 1, Role: "staff_admin", Permissions: map[string]Permission{"assignments": {View: true}}}
	for _, c := range []struct {
		filter       string
		total, first int64
	}{
		{"page=2", 3, 2}, {"page=4", 3, 3}, {"page=1&status=hidden", 1, 3}, {"page=1&status=active", 1, 1}, {"page=1&status=ended", 1, 2}, {"page=1&type=Право", 2, 1}, {"page=1&search=%25_", 1, 1}, {"page=1&type=Химия&status=active", 0, 0},
	} {
		req := httptest.NewRequest("GET", "/?view=admin&limit=1&"+c.filter, nil)
		raw, code, err := s.assignments(req, a, 2, References{})
		if err != nil || code != 200 {
			t.Fatalf("%s: %v", c.filter, err)
		}
		data := raw.(map[string]any)
		p := data["pagination"].(map[string]any)
		rows := data["items"].([]map[string]any)
		if num(p["total_items"]) != c.total || num(p["total_pages"]) != max(int64(1), c.total) || int64(len(rows)) != min(int64(1), c.total) || c.first > 0 && num(rows[0]["id"]) != c.first {
			t.Fatalf("%s: unexpected page %v", c.filter, data)
		}
	}
}
