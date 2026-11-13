package exams

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestV2SQLTemplateReadsOnlyScopeMetadata(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	if _, err := db.Exec(`UPDATE exam_questions_v2 SET data='{"id":"unreadable"}' WHERE organization_id=? AND exam_id=?`, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	request := func(actor Actor, kind string) *httptest.ResponseRecorder {
		s := &Server{DB: db, Deps: &performanceIdentity{actor: actor, members: f.p.Members}}
		r := httptest.NewRequest("GET", fmt.Sprintf("/v1/exams/%d/imports/%s/template", f.e.ID, kind), nil)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, kind := range []string{"questions", "assignments"} {
		w := request(f.admin, kind)
		if w.Code != 200 || !strings.HasPrefix(w.Body.String(), "PK") || !strings.Contains(w.Header().Get("Content-Type"), "spreadsheetml") {
			t.Fatalf("static template hydrated question data: %d %s", w.Code, w.Body.String())
		}
	}
	foreign := f.admin
	foreign.OrganizationID++
	if w := request(foreign, "questions"); w.Code != 404 {
		t.Fatal("template leaked across organization", w.Code)
	}
	if w := request(f.student, "questions"); w.Code != 403 {
		t.Fatal("student downloaded staff template", w.Code)
	}
}
