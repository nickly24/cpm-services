package exams

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

type v2DefinitionMetadataCache struct {
	mu      sync.Mutex
	entries map[v2DefinitionCacheKey]immutableDefinition
}

type v2DefinitionCacheKey struct {
	org, exam int64
	version   string
}

func (c *v2DefinitionMetadataCache) load(ctx context.Context, q V2Querier, org, exam int64, version string) (immutableDefinition, error) {
	key := v2DefinitionCacheKey{org, exam, version}
	c.mu.Lock()
	definition, ok := c.entries[key]
	c.mu.Unlock()
	if ok {
		return definition, nil
	}
	definition, err := v2LoadDefinition(ctx, q, org, exam, version, true, true)
	if err != nil {
		return definition, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= 256 || c.entries == nil {
		c.entries = make(map[v2DefinitionCacheKey]immutableDefinition)
	}
	c.entries[key] = definition
	return definition, nil
}

// Read the latest question and at most two rounds in one statement. The previous
// round is needed by the workspace DTO. Rows are bounded by commission size.
func v2ReadCurrentQuestion(ctx context.Context, q V2Querier, org, id, division, attempt int64, at *Attempt) error {
	if at.DefinitionKey == "" || at.Status != "in_progress" {
		return nil
	}
	const query = `WITH current_question AS (
		SELECT id, question_id, data FROM exam_presented_questions_v2
		WHERE organization_id=? AND exam_id=? AND division_id=? AND attempt_id=?
		ORDER BY sequence_no DESC LIMIT 1
	), recent_rounds AS (
		SELECT r.id, r.round_no, r.data FROM exam_rounds_v2 r JOIN current_question p ON p.id=r.presented_id
		WHERE r.organization_id=? AND r.exam_id=? AND r.division_id=? AND r.attempt_id=?
		ORDER BY r.round_no DESC LIMIT 2
	)
	SELECT p.data, q.data, r.data, v.account_id, v.data
	FROM current_question p
	JOIN exam_definition_questions_v2 q ON q.organization_id=? AND q.exam_id=? AND q.definition_key=? AND q.id=p.question_id
	LEFT JOIN recent_rounds r ON TRUE
	LEFT JOIN exam_votes_v2 v ON v.organization_id=? AND v.exam_id=? AND v.division_id=? AND v.attempt_id=?
	 AND v.presented_id=p.id AND v.round_id=r.id
	ORDER BY r.round_no, v.account_id`
	rows, err := q.QueryContext(ctx, query, org, id, division, attempt, org, id, division, attempt,
		org, id, at.DefinitionKey, org, id, division, attempt)
	if err != nil {
		return err
	}
	defer rows.Close()
	var presented Presented
	for rows.Next() {
		var pdata, qdata, rdata []byte
		var account sql.NullInt64
		var voteData []byte
		if err = rows.Scan(&pdata, &qdata, &rdata, &account, &voteData); err != nil {
			return err
		}
		if presented.ID == 0 {
			if err = v2Unmarshal(pdata, &presented); err != nil {
				return err
			}
			if err = v2Unmarshal(qdata, &presented.Question); err != nil {
				return err
			}
		}
		if rdata == nil {
			continue
		}
		var round Round
		if err = v2Unmarshal(rdata, &round); err != nil {
			return err
		}
		n := len(presented.Rounds)
		if n == 0 || presented.Rounds[n-1].ID != round.ID {
			round.Votes = map[int64]int{}
			round.VoteTimes = map[int64]time.Time{}
			presented.Rounds = append(presented.Rounds, round)
		}
		if account.Valid {
			current := &presented.Rounds[len(presented.Rounds)-1]
			var vote v2Vote
			if err = v2Unmarshal(voteData, &vote); err != nil {
				return err
			}
			current.Votes[account.Int64] = vote.Value
			if vote.At != nil {
				current.VoteTimes[account.Int64] = *vote.At
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if presented.ID != 0 {
		at.Presented = []Presented{presented}
	}
	return nil
}

// The last unanimous vote needs the earlier scores and, only when choosing an
// extra question, the question index and usage. No other attempt is hydrated.
func v2LoadVoteFinish(ctx context.Context, tx *sql.Tx, e *Exam, d *Division, at *Attempt, raw []byte) error {
	q := currentQuestion(at)
	if q == nil || q.Status != "open" || len(q.Rounds) == 0 {
		return nil
	}
	round := &q.Rounds[len(q.Rounds)-1]
	if round.Status != "open" || len(round.Votes)+1 != len(at.Members) {
		return nil
	}
	var input voteInput
	value, err := parseVote(raw, &input)
	if err != nil || q.ID != *input.PresentedID || round.ID != *input.RoundID {
		return nil // The command owns input validation and the error response.
	}
	for _, previous := range round.Votes {
		if previous != value {
			return nil
		}
	}
	remaining := 0
	for _, part := range at.Parts {
		remaining += part.Quota - at.Progress[part.ID]
	}
	if q.Purpose == "regular" && remaining > 1 {
		return nil
	}

	// The DTO includes the total number of questions and the scorer uses the
	// awarded points. Prior rows cannot be changed by this command.
	org, id := e.OrganizationID, e.ID
	scope := []any{d.ID, at.ID}
	history, err := v2Read(ctx, tx, "exam_presented_questions_v2", org, id,
		" AND division_id=? AND attempt_id=? AND sequence_no<?", append(scope, q.Sequence),
		"JSON_OBJECT('id',id,'sequence_no',sequence_no,'purpose',JSON_EXTRACT(data,'$.purpose'),'status',status,'awarded_half',JSON_EXTRACT(data,'$.awarded_half'))")
	if err != nil {
		return err
	}
	presented := make([]Presented, 0, len(history)+1)
	score := 0
	for _, row := range history {
		var previous Presented
		if err = v2Unmarshal(row.Data, &previous); err != nil {
			return err
		}
		presented = append(presented, previous)
		if previous.Purpose == "regular" && previous.Status == "consensus" {
			score += previous.AwardedHalf
		}
	}
	presented = append(presented, *q)
	at.Presented = presented

	extra := false
	if at.Phase == "tie_breaker" {
		direction, er := extraDirection(value, at.Config.TieBreakerHalfMode)
		extra = er == nil && direction == "repeat"
	} else if at.Config.FractionalMode == "extra_question" {
		for _, part := range at.Parts {
			if part.ID == q.Question.PartID {
				score += value * part.Weight
				break
			}
		}
		extra = score%2 != 0
	}
	if extra {
		index, er := v2Read(ctx, tx, "exam_definition_questions_v2", org, id, " AND definition_key=?",
			[]any{at.DefinitionKey}, "JSON_OBJECT('id',id,'part_id',part_id,'revision',JSON_EXTRACT(data,'$.revision'))")
		if er != nil {
			return er
		}
		for _, row := range index {
			var question Question
			if err = v2Unmarshal(row.Data, &question); err != nil {
				return err
			}
			at.Questions = append(at.Questions, question)
		}
		usage, er := v2Read(ctx, tx, "exam_question_usage_v2", org, id, " AND division_id=? AND attempt_id=?", scope, "")
		if er != nil {
			return er
		}
		for _, row := range usage {
			var item Usage
			if err = v2Unmarshal(row.Data, &item); err != nil {
				return err
			}
			at.Usage[row.num("question_id")] = item
		}
		return nil
	}
	return v2ReadVoteResultContext(ctx, tx, e, d, at)
}

func v2ReadVoteResultContext(ctx context.Context, tx *sql.Tx, e *Exam, d *Division, at *Attempt) error {
	org, id, student := e.OrganizationID, e.ID, at.Student.AccountID
	assignments, err := v2Read(ctx, tx, "exam_assignments_v2", org, id,
		" AND division_id=? AND student_account_id=?", []any{d.ID, student}, "")
	if err != nil {
		return err
	}
	for _, row := range assignments {
		var assignment Assignment
		if err = v2Unmarshal(row.Data, &assignment); err != nil {
			return err
		}
		d.Assignments = append(d.Assignments, assignment)
	}
	siblings, err := v2Read(ctx, tx, "exam_attempts_v2", org, id,
		" AND division_id=? AND student_account_id=? AND id<>?", []any{d.ID, student, at.ID}, "")
	if err != nil {
		return err
	}
	for _, row := range siblings {
		var sibling Attempt
		if err = v2Unmarshal(row.Data, &sibling); err != nil {
			return err
		}
		d.Attempts = append(d.Attempts, sibling)
	}
	return nil
}
