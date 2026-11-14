package exams

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// Measure from the end of SELECT FOR UPDATE through the end of COMMIT using
// MySQL server timestamps. This approximates lock hold time and excludes waiting
// to acquire it. Prepared statements are counted once, at execution.
func TestV2VoteConcurrentMetrics(t *testing.T) {
	if os.Getenv("CPM_EXAMS_VOTE_METRICS") != "1" {
		t.Skip("requires timed statements and a dedicated local MySQL server")
	}
	monitor := v2TestDB(t)
	raw, err := os.ReadFile(os.Getenv("CPM_EXAMS_V2_DSN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	// Use the same server-side prepared statements as the service.
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	final := os.Getenv("CPM_EXAMS_VOTE_FINAL") == "1"
	large := os.Getenv("CPM_EXAMS_VOTE_LARGE") == "1"
	for i := 0; i < 25; i++ {
		if _, err = monitor.Exec("TRUNCATE TABLE performance_schema.events_statements_history_long"); err != nil {
			t.Fatal(err)
		}
		f := v2SeedTest(t, monitor)
		if large {
			for len(f.e.Questions) < 5000 {
				question := f.e.Questions[len(f.e.Questions)%8]
				question.ID = f.e.Alloc()
				f.e.Questions = append(f.e.Questions, question)
			}
		}
		f.start(t)
		expected := "consensus"
		if final {
			f.consensus(t, 1)
			f.next(t)
			expected = "completed"
		}
		tx, err := monitor.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err = StoreV2Snapshot(context.Background(), tx, f.e); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		s := &Server{DB: db, Deps: &voteTestIdentity{actors: map[string]Actor{"one": f.x1, "two": f.x2}}}
		if _, err = s.v2Reserve(context.Background(), f.e.OrganizationID, f.e.ID); err != nil {
			t.Fatal(err)
		}
		at := f.attempt()
		q := currentQuestion(at)
		route := fmt.Sprintf("/v1/exams/%d/attempts/%d/vote", f.e.ID, at.ID)
		body := fmt.Sprintf(`{"presented_question_id":%d,"round_id":%d,"value":1}`, q.ID, q.Rounds[0].ID)
		if os.Getenv("CPM_EXAMS_VOTE_WARM") == "1" {
			stale := fmt.Sprintf(`{"presented_question_id":%d,"round_id":%d,"value":1}`, q.ID, q.Rounds[0].ID+1)
			if got := voteTestCall(s, http.MethodPost, route, "one", UUID(), stale); got.code != 409 {
				t.Fatal(got)
			}
			if _, err = monitor.Exec("TRUNCATE TABLE performance_schema.events_statements_history_long"); err != nil {
				t.Fatal(err)
			}
		}
		fire := make(chan struct{})
		done := make(chan voteTestResponse, 2)
		for _, who := range []string{"one", "two"} {
			go func() {
				<-fire
				done <- voteTestCall(s, http.MethodPost, route, who, UUID(), body)
			}()
		}
		close(fire)
		a, b := <-done, <-done
		if a.code != 200 || b.code != 200 || !strings.Contains(a.body+b.body, "vote_recorded") || !strings.Contains(a.body+b.body, `"outcome":"`+expected+`"`) {
			t.Fatalf("votes failed: %+v %+v", a, b)
		}
		var count int
		if err = monitor.QueryRow("SELECT COUNT(*) FROM exam_votes_v2 WHERE organization_id=? AND exam_id=? AND attempt_id=? AND presented_id=?", f.e.OrganizationID, f.e.ID, at.ID, q.ID).Scan(&count); err != nil || count != 2 {
			t.Fatalf("expected both committed votes, got %d: %v", count, err)
		}
		// The fourth transactional statement is the attempt lock on both
		// versions. Count the executed statements without prepare/close.
		const statements = "performance_schema.events_statements_history_long"
		rows, err := monitor.Query(`
WITH vote_transactions AS (
 SELECT thread_id, event_id, timer_end
 FROM ` + statements + ` c
 WHERE event_name='statement/sql/commit'
 AND EXISTS (SELECT 1 FROM ` + statements + ` x WHERE x.thread_id=c.thread_id
 AND x.event_id<c.event_id AND x.sql_text='SET TRANSACTION ISOLATION LEVEL READ COMMITTED')
),
 numbered AS (
 SELECT c.thread_id, c.timer_end AS committed_at, s.timer_wait, s.timer_end,
 (SELECT COUNT(*) FROM ` + statements + ` p WHERE p.thread_id=c.thread_id
  AND p.event_name='statement/com/Execute' AND p.nesting_event_id IS NULL AND p.event_id<c.event_id) AS outside_count,
 ROW_NUMBER() OVER (PARTITION BY c.thread_id ORDER BY s.event_id) AS ordinal,
 COUNT(*) OVER (PARTITION BY c.thread_id) AS commands
 FROM vote_transactions c JOIN ` + statements + ` s ON s.thread_id=c.thread_id
 AND s.event_id<c.event_id AND s.nesting_event_id=(
   SELECT MAX(b.event_id)+1 FROM ` + statements + ` b
   WHERE b.thread_id=c.thread_id AND b.event_id<c.event_id AND b.sql_text='START TRANSACTION')
 WHERE s.event_name='statement/com/Execute'
 )
SELECT commands+outside_count, commands-4, (committed_at-timer_end)/1000000000, timer_wait/1000000000
FROM numbered WHERE ordinal=4 ORDER BY timer_end`)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var queries, lockedQueries int
			var locked, acquire float64
			if err = rows.Scan(&queries, &lockedQueries, &locked, &acquire); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			t.Logf("sample=%02d order=%d queries=%d locked_queries=%d hold_ms=%.6f acquire_ms=%.6f", i, n, queries, lockedQueries, locked, acquire)
			n++
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil || n != 2 {
			t.Fatalf("expected two recorded locks, got %d: %v", n, err)
		}
	}
}
