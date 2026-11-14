package exams

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const attemptWaitTimeout = 16 * time.Second

type attemptChangeKey struct {
	org, exam, division, attempt int64
}

type attemptWaiters struct {
	changed chan struct{}
	count   int
}

type attemptChangeHub struct {
	mu   sync.Mutex
	keys map[attemptChangeKey]*attemptWaiters
}

func (h *attemptChangeHub) subscribe(key attemptChangeKey) (<-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.keys == nil {
		h.keys = make(map[attemptChangeKey]*attemptWaiters)
	}
	group := h.keys[key]
	if group == nil {
		group = &attemptWaiters{changed: make(chan struct{})}
		h.keys[key] = group
	}
	group.count++
	return group.changed, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if group.count--; group.count == 0 && h.keys[key] == group {
			delete(h.keys, key)
		}
	}
}

func (h *attemptChangeHub) notify(key attemptChangeKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if group := h.keys[key]; group != nil {
		delete(h.keys, key)
		close(group.changed)
	}
}

func (s *Server) v2ReadAttemptState(ctx context.Context, a Actor, id int64, p Params) (map[string]any, time.Duration, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	e, err := v2ThinAttempt(ctx, tx, a.OrganizationID, id, p.DivisionID, p.AttemptID, true)
	if err != nil {
		return nil, 0, err
	}
	if err = v2Access(e, a, "state", p, false); err != nil {
		return nil, 0, err
	}
	p.Now = time.Now().UTC()
	out, err := Query(e, a, "state", p)
	if err != nil {
		return nil, 0, err
	}
	delay := attemptWaitTimeout
	config := e.Divisions[p.DivisionID].Config
	for _, boundary := range []*time.Time{config.StartAt, config.EndAt} {
		if boundary != nil && boundary.After(p.Now) {
			delay = min(delay, boundary.Sub(p.Now)+time.Millisecond)
		}
	}
	return out.(map[string]any), delay, nil
}

func (s *Server) v2AttemptState(w http.ResponseWriter, r *http.Request, a Actor, id int64, p Params) {
	const stateParam = "since_state_version"
	ctx := r.Context()
	state, e1 := strconv.ParseInt(p.Query[stateParam], 10, 64)
	ov, e2 := strconv.ParseInt(p.Query["since_ov_revision"], 10, 64)
	revision := p.Query["since_workspace_revision"]
	wait := p.Query[stateParam] != ""
	if wait && (e1 != nil || e2 != nil || state < 1 || ov < 0 || len(revision) > 128) {
		failure(w, Bad("invalid_attempt_state"))
		return
	}
	key := attemptChangeKey{a.OrganizationID, id, p.DivisionID, p.AttemptID}
	for {
		// Subscribe before the read so a commit between read and wait cannot be missed.
		var changed, examChanged <-chan struct{}
		cancel := func() {}
		if wait {
			var stopAttempt, stopExam func()
			changed, stopAttempt = s.attemptChanges.subscribe(key)
			examChanged, stopExam = s.attemptChanges.subscribe(attemptChangeKey{org: key.org, exam: key.exam})
			cancel = func() {
				stopAttempt()
				stopExam()
			}
		}
		out, delay, err := s.v2ReadAttemptState(ctx, a, id, p)
		if err != nil {
			cancel()
			if ctx.Err() == nil {
				failure(w, err)
			}
			return
		}
		if !wait || out["state_version"] != state || out["ov_revision"] != ov ||
			(revision != "" && out["workspace_revision"] != revision) || out["status"] == "completed" {
			cancel()
			out["long_poll"] = true
			respond(w, http.StatusOK, out)
			return
		}
		// The read transaction has already ended. A timeout rechecks the DB to
		// cover other instances, admin writes and scheduled window boundaries.
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			cancel()
			return
		case <-timer.C:
		case <-changed:
		case <-examChanged:
		}
		timer.Stop()
		cancel()
		wait = false
	}
}
