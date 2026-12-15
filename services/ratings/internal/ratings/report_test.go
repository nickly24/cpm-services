package ratings

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCompactReportWarmUpAndPublicationChange(t *testing.T) {
	store, mock := mockStore(t)
	s := Server{Store: store}
	actor := Actor{OrganizationID: 11, Role: "supervisor"}
	j := fixtureJob()
	j.Status = "completed"
	j.Total = 1
	expectRows := func(job Job) {
		account, _ := json.Marshal(Account{AccountID: 71})
		result := detailedReadyResult()
		result.JobID = job.ID
		result.Revision = job.Revision
		output, _ := json.Marshal(result)
		mock.ExpectQuery("SELECT profile,output FROM ratings_items_v1").WithArgs(job.ID).
			WillReturnRows(sqlmock.NewRows([]string{"profile", "output"}).AddRow(account, output))
	}
	read := func(job Job, cold bool) string {
		t.Helper()
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT published_job_id FROM ratings_scopes_v1").WithArgs(job.OrganizationID, job.DivisionID).
			WillReturnRows(sqlmock.NewRows([]string{"published_job_id"}).AddRow(job.ID))
		mock.ExpectQuery("SELECT .*NULL AS snapshot.* FROM ratings_jobs_v1").
			WithArgs(job.ID, job.OrganizationID, job.DivisionID).WillReturnRows(jobRows(job))
		mock.ExpectCommit()
		if cold {
			expectRows(job)
		}
		w := httptest.NewRecorder()
		s.report(w, httptest.NewRequest("GET", "/report?view=compact", nil), actor, job.DivisionID)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"version_id":"`+job.ID+`"`) ||
			strings.Contains(w.Body.String(), "freshness") || !strings.Contains(w.Body.String(), `[[0,0,"ready"],[1,0,"missing"]]`) {
			t.Fatal("wrong publication or result", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	expectRows(j)
	store.warmReport(context.Background(), j)
	first := read(j, false)
	j.ID = uuid()
	j.Revision++
	if read(j, true) == first {
		t.Fatal("stale version after publication")
	}
	read(j, false)
}

func TestCompactReportEmptyAndRejectedViews(t *testing.T) {
	store, mock := mockStore(t)
	s := Server{Store: store}
	actor := Actor{OrganizationID: 11, Role: "admin", OrganizationAdmin: true}
	for _, query := range []string{"view=", "view=compact&view=compact", "view=other"} {
		w := httptest.NewRecorder()
		s.report(w, httptest.NewRequest("GET", "/report?"+query, nil), actor, 17)
		if w.Code != 400 {
			t.Fatalf("%s accepted", query)
		}
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT published_job_id FROM ratings_scopes_v1").WithArgs(int64(11), int64(17)).
		WillReturnRows(sqlmock.NewRows([]string{"published_job_id"}))
	mock.ExpectCommit()
	w := httptest.NewRecorder()
	s.report(w, httptest.NewRequest("GET", "/report?view=compact", nil), actor, 17)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"publication":null`) || !strings.Contains(w.Body.String(), `"students":[]`) {
		t.Fatal(w.Body.String())
	}
}

func TestCompactReportRejectsMalformedOrForeignRows(t *testing.T) {
	for _, mutate := range []func(*Result){
		func(r *Result) { r.OrganizationID++ },
		func(r *Result) { r.DivisionID++ },
		func(r *Result) { r.AccountID++ },
		func(r *Result) { r.Revision++ },
		func(r *Result) { r.JobID = uuid() },
		func(r *Result) { r.Final = nil },
		func(r *Result) { r.Status = "failed" },
		func(r *Result) { r.Homework = json.RawMessage(`{"rating":0,"details":null}`) },
		func(r *Result) {
			changeResultDetail(t, r, "exams", func(d map[string]json.RawMessage) { delete(d, "score") })
		},
		func(r *Result) {
			changeResultDetail(t, r, "tests", func(d map[string]json.RawMessage) { d["calculation_status"] = json.RawMessage(`"invalid"`) })
		},
	} {
		row := publishedRow{Account: Account{AccountID: 71}, Result: detailedReadyResult()}
		mutate(&row.Result)
		if newReportBuilder().compactRow(fixtureJob(), &row) == nil {
			t.Fatal("invalid row accepted")
		}
	}
}

func TestReportCacheCoalescesReadsAndRetriesFailures(t *testing.T) {
	var cache reportCache
	var calls atomic.Int32
	key := reportKey{11, 17, uuid(), 1}
	if _, err := cache.get(context.Background(), key, func() ([]byte, error) { return nil, unavailable }); err == nil {
		t.Fatal("failure hidden")
	}
	var wg sync.WaitGroup
	entered, release := make(chan struct{}), make(chan struct{})
	build := func() ([]byte, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return []byte("immutable"), nil
	}
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, err := cache.get(context.Background(), key, build)
			if err != nil || string(data) != "immutable" {
				t.Error(err)
			}
		}()
	}
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.get(ctx, key, build); !errors.Is(err, context.Canceled) {
		t.Error("waiter ignored cancellation")
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicate builds", calls.Load())
	}
	for range reportCacheEntries {
		k := key
		k.job = uuid()
		if _, err := cache.get(context.Background(), k, build); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.recent) != reportCacheEntries || cache.size != reportCacheEntries*len("immutable") {
		t.Fatal("unbounded cache")
	}
	if _, err := cache.get(context.Background(), key, build); err != nil || calls.Load() != reportCacheEntries+2 {
		t.Fatal("oldest entry not evicted")
	}
}
