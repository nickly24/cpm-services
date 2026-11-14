package exams

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestV2SQLLongPollReleasesConnectionAndWakesAfterCommit(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.start(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := &Server{DB: db, Deps: &voteTestIdentity{actors: map[string]Actor{"one": f.x1, "two": f.x2, "outsider": f.x3}}}
	at := f.attempt()
	path := fmt.Sprintf("/v1/exams/%d/attempts/%d", f.e.ID, at.ID)
	digest := voteTestCall(s, http.MethodGet, path+"/state", "two", "", "")
	var initial struct {
		Data struct {
			WorkspaceRevision string `json:"workspace_revision"`
			StateVersion      int64  `json:"state_version"`
			LongPoll          bool   `json:"long_poll"`
		}
	}
	if digest.code != 200 || json.Unmarshal([]byte(digest.body), &initial) != nil || !initial.Data.LongPoll {
		t.Fatal(digest)
	}
	waitPath := path + fmt.Sprintf("/state?since_state_version=%d&since_ov_revision=0&since_workspace_revision=%s",
		initial.Data.StateVersion, url.QueryEscape(initial.Data.WorkspaceRevision))
	if forbidden := voteTestCall(s, http.MethodGet, waitPath, "outsider", "", ""); forbidden.code != 404 {
		t.Fatal(forbidden)
	}
	startWait := func() (<-chan voteTestResponse, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)
		req := httptest.NewRequest(http.MethodGet, waitPath, nil).WithContext(ctx)
		req.Header.Set("X-Test-Examiner", "two")
		out := make(chan voteTestResponse, 1)
		go func() {
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, req)
			out <- voteTestResponse{w.Code, w.Body.String()}
		}()
		key := attemptChangeKey{f.e.OrganizationID, f.e.ID, 1, at.ID}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			s.attemptChanges.mu.Lock()
			group := s.attemptChanges.keys[key]
			s.attemptChanges.mu.Unlock()
			if group != nil && db.Stats().InUse == 0 {
				return out, cancel
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("long poll did not subscribe and release DB connection")
		return nil, cancel
	}
	cancelled, cancel := startWait()
	cancel()
	<-cancelled
	s.attemptChanges.mu.Lock()
	left := len(s.attemptChanges.keys)
	s.attemptChanges.mu.Unlock()
	if left != 0 {
		t.Fatalf("aborted request left %d subscriptions", left)
	}

	waiting, cancel := startWait()
	defer cancel()
	select {
	case result := <-waiting:
		t.Fatalf("returned while unchanged: %+v", result)
	default:
	}
	q := currentQuestion(at)
	body := fmt.Sprintf(`{"presented_question_id":%d,"round_id":%d,"value":1}`, q.ID, q.Rounds[0].ID)
	began := time.Now()
	vote := voteTestCall(s, http.MethodPost, path+"/vote", "one", UUID(), body)
	if vote.code != http.StatusOK {
		t.Fatal(vote)
	}
	select {
	case result := <-waiting:
		t.Logf("vote and waiting state response: %s", time.Since(began))
		if result.code != http.StatusOK || !strings.Contains(result.body, fmt.Sprintf(`"state_version":%d`, initial.Data.StateVersion+1)) {
			t.Fatal(result)
		}
	case <-time.After(time.Second):
		t.Fatal("committed vote did not wake the waiting page")
	}
}
