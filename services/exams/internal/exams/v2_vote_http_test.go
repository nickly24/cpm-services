package exams

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type voteTestIdentity struct {
	performanceIdentity
	actors map[string]Actor
}

func (i voteTestIdentity) Identify(r *http.Request) (Actor, error) {
	a, ok := i.actors[r.Header.Get("X-Test-Examiner")]
	if !ok {
		return Actor{}, Denied
	}
	return a, nil
}

type voteTestResponse struct {
	code int
	body string
}

func voteTestCall(s *Server, method, path, who, key, body string) voteTestResponse {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Test-Examiner", who)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return voteTestResponse{w.Code, w.Body.String()}
}

func TestV2SQLVoteExtraQuestionAndRepeatedRound(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	f.e.Divisions[1].Config.FractionalMode = "extra_question"
	f.e.Divisions[1].Config.TieBreakerSourceMode = "any_part"
	f.e.Divisions[1].Config.TieBreakerHalfMode = "repeat"
	f.start(t)
	f.consensus(t, 0.5)
	f.next(t)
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
	s := &Server{DB: db, Deps: &voteTestIdentity{actors: map[string]Actor{"one": f.x1, "two": f.x2}}}
	at := f.attempt()
	route := fmt.Sprintf("/v1/exams/%d/attempts/%d/vote", f.e.ID, at.ID)
	q := currentQuestion(at)
	presented, round := q.ID, q.Rounds[0].ID

	for i, scenario := range []struct {
		value   string
		outcome string
	}{{"0.5", "next_extra"}, {"0.5", "next_extra"}, {"1", "completed"}} {
		payload := fmt.Sprintf(`{"presented_question_id":%d,"round_id":%d,"value":%s}`, presented, round, scenario.value)
		for _, who := range []string{"one", "two"} {
			res := voteTestCall(s, http.MethodPost, route, who, UUID(), payload)
			if res.code != http.StatusOK {
				t.Fatal(res)
			}
			if who == "one" {
				continue
			}
			var data struct {
				Data struct {
					Outcome string `json:"outcome"`
					Attempt struct {
						Current struct {
							ID       int64  `json:"id"`
							Question string `json:"question_text"`
							Round    struct {
								ID int64 `json:"id"`
							} `json:"round"`
						} `json:"current_question"`
						Result struct {
							Raw        float64 `json:"raw_total"`
							Rounded    int     `json:"rounded_total"`
							Resolution string  `json:"resolution_type"`
						} `json:"result"`
					} `json:"attempt"`
				}
			}
			if err := json.Unmarshal([]byte(res.body), &data); err != nil || data.Data.Outcome != scenario.outcome {
				t.Fatalf("unexpected result in phase %d: %v %s", i, err, res.body)
			}
			got := data.Data.Attempt
			if scenario.outcome == "completed" {
				if got.Result.Raw != 2.5 || got.Result.Rounded != 3 || got.Result.Resolution != "tie_breaker_up" {
					t.Fatal(got.Result)
				}
			} else {
				if got.Current.ID == presented || got.Current.Round.ID == 0 || got.Current.Question == "" {
					t.Fatal(got.Current)
				}
				presented, round = got.Current.ID, got.Current.Round.ID
			}
		}
	}
}
