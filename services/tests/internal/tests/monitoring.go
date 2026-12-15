package tests

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// This is the display rule in attemptView. Use one clock for every row, the
// filter and the counters, including attempts awaiting offline delivery.
func monitoringStatus(now time.Time) bson.M {
	expired := catalogExpr("$and",
		catalogExpr("$eq", "$status", "in_progress"),
		catalogExpr("$eq", "$practice", false),
		catalogExpr("$lt", "$answer_deadline", now))
	return catalogExpr("$cond", expired, "expired_pending_upload", "$status")
}

type submissionSummary struct {
	DivisionID         int64    `json:"division_id" bson:"-"`
	Accepted           int64    `json:"accepted" bson:"accepted"`
	Ready              int64    `json:"ready" bson:"ready"`
	Queued             int64    `json:"queued" bson:"-"`
	Failed             int64    `json:"failed" bson:"failed"`
	AverageScore       *float64 `json:"average_score" bson:"average_score"`
	AttemptsActive     int64    `json:"attempts_active" bson:"attempts_active"`
	AttemptsInProgress int64    `json:"attempts_in_progress" bson:"attempts_in_progress"`
	AttemptsExpired    int64    `json:"attempts_expired" bson:"attempts_expired"`
}

func (s *Store) monitoringAggregate(r *http.Request, pipeline mongo.Pipeline, out any) error {
	cursor, err := s.Attempts().Aggregate(r.Context(), pipeline)
	if err != nil {
		return err
	}
	defer cursor.Close(r.Context())
	if !cursor.Next(r.Context()) {
		// Empty summaries keep zero counters and a null average.
		return cursor.Err()
	}
	return cursor.Decode(out)
}

func (s *Server) submissionStats(r *http.Request, actor Actor, division int64) (any, int, error) {
	filter, err := submissionFilter(r, actor, division)
	if err != nil {
		return nil, 0, err
	}
	// Only an unfiltered summary includes unsubmitted attempts. Keep the same
	// organization, division, account, test, practice and reset predicates.
	if filter["calculation_status"] == nil {
		delete(filter, "status")
	}
	accepted := catalogExpr("$eq", "$status", "accepted")
	ready := catalogExpr("$and", accepted, catalogExpr("$eq", "$calculation_status", "ready"))
	failed := catalogExpr("$and", accepted, catalogExpr("$eq", "$calculation_status", "failed"))
	count := func(condition bson.M) bson.M {
		return bson.M{"$sum": catalogExpr("$cond", condition, 1, 0)}
	}
	pipeline := mongo.Pipeline{
		catalogStage("$match", filter),
		catalogStage("$project", bson.M{"_id": 0, "status": monitoringStatus(time.Now().UTC()), "calculation_status": 1, "score": "$result.score"}),
		catalogStage("$group", bson.M{
			"_id": nil, "accepted": count(accepted), "ready": count(ready), "failed": count(failed),
			"average_score":        bson.M{"$avg": catalogExpr("$cond", ready, "$score", nil)},
			"attempts_active":      count(catalogExpr("$ne", "$status", "accepted")),
			"attempts_in_progress": count(catalogExpr("$eq", "$status", "in_progress")),
			"attempts_expired":     count(catalogExpr("$eq", "$status", "expired_pending_upload")),
		}),
	}
	var out submissionSummary
	if err := s.Store.monitoringAggregate(r, pipeline, &out); err != nil {
		return nil, 0, err
	}
	out.DivisionID = division
	out.Queued = out.Accepted - out.Ready - out.Failed
	return out, 200, nil
}

// A projected page never hydrates an Attempt or a version of the test bank.
type monitoringRow struct {
	ID                  bson.ObjectID  `bson:"_id"`
	AccountID           int64          `bson:"account_id"`
	TestID              bson.ObjectID  `bson:"test_id"`
	Revision            int64          `bson:"revision"`
	SubmissionID        *bson.ObjectID `bson:"submission_id"`
	Status              string         `bson:"status"`
	StartedAt           time.Time      `bson:"started_at"`
	AnswerDeadline      time.Time      `bson:"answer_deadline"`
	AnsweredCount       int            `bson:"answered_count"`
	TotalQuestions      int            `bson:"total_questions"`
	AcceptedAt          *time.Time     `bson:"accepted_at"`
	CalculationStatus   string         `bson:"calculation_status"`
	CalculationRevision int64          `bson:"calculation_revision"`
	Score               *int           `bson:"score"`
}

func (row monitoringRow) item(name string, submitted bool, now time.Time) map[string]any {
	if name == "" {
		name = "Аккаунт " + strconv.FormatInt(row.AccountID, 10)
	}
	item := map[string]any{
		"account_id": row.AccountID, "full_name": name, "test_id": row.TestID,
		"revision": row.Revision, "submission_id": row.SubmissionID,
		"answered_count": row.AnsweredCount, "total_questions": row.TotalQuestions,
	}
	if submitted {
		item["attempt_id"], item["accepted_at"] = row.ID, row.AcceptedAt
		item["calculation_status"], item["calculation_revision"] = row.CalculationStatus, row.CalculationRevision
		item["result"] = nil
		if row.CalculationStatus == "ready" && row.Score != nil {
			item["result"] = map[string]int{"score": *row.Score}
		}
	} else {
		item["id"], item["status"], item["server_time"] = row.ID, row.Status, now
		item["started_at"], item["answer_deadline"] = row.StartedAt, row.AnswerDeadline
	}
	return item
}

// Match exactly the name shown to the viewer. For removed memberships and
// results-only staff this is the account label, never a hidden profile name.
// The separate $or preserves any explicit account_id constraint.
func monitoringNameFilter(names map[int64]string, search string) bson.A {
	search = strings.ToLower(search)
	known, matches := []int64{}, []int64{}
	for id, name := range names {
		known = append(known, id)
		if strings.Contains(strings.ToLower(name), search) {
			matches = append(matches, id)
		}
	}
	label := catalogExpr("$concat", "аккаунт ", bson.M{"$toString": "$account_id"})
	return bson.A{
		bson.M{"account_id": bson.M{"$in": matches}},
		bson.M{"account_id": bson.M{"$nin": known}, "$expr": catalogExpr("$gte", catalogExpr("$indexOfBytes", label, catalogLiteral(search)), 0)},
	}
}

func (s *Server) compactMonitoringPage(r *http.Request, actor Actor, division int64, filter bson.M, limit, offset int64, submitted bool) (any, int, error) {
	if !actorResults(actor, false) {
		return nil, 0, denied
	}
	if filter["test_id"] == nil {
		return nil, 0, bad("test_id_required")
	}
	search := r.URL.Query().Get("search")
	if !validText(search, 500, false) {
		return nil, 0, bad("invalid_search")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	projection := bson.M{
		"test_id": 1, "account_id": 1, "revision": 1, "started_at": 1, "submission_id": 1,
		"answered_count": catalogSize("$answers"), "total_questions": catalogSize("$question_order"),
	}
	order := bson.D{{Key: "started_at", Value: -1}, {Key: "_id", Value: -1}}
	if submitted {
		projection["accepted_at"], projection["calculation_status"], projection["calculation_revision"] = 1, 1, 1
		// A pending recalculation must rank below a confirmed zero even if an old result exists.
		projection["score"] = catalogExpr("$cond", catalogExpr("$eq", "$calculation_status", "ready"), "$result.score", nil)
		order = append(bson.D{{Key: "score", Value: -1}}, order...)
	} else {
		status := monitoringStatus(now)
		switch state := r.URL.Query().Get("status"); state {
		case "", "all":
		case "active":
			filter["status"] = bson.M{"$in": bson.A{"in_progress", "expired_pending_upload"}}
		case "in_progress", "expired_pending_upload", "accepted":
			filter["$expr"] = catalogExpr("$eq", status, state)
		default:
			return nil, 0, bad("invalid_status")
		}
		projection["status"], projection["answer_deadline"] = status, 1
	}
	names := map[int64]string{}
	// Same access as Core's users.view. test-results.view alone must never
	// grant a directory read or reveal a name via filtered totals.
	if actor.Role == "admin" && actor.OrganizationAdmin || actor.Role == "staff_admin" && actor.Permissions["users"].View {
		people, err := s.externalPeople(r.Context(), actor.OrganizationID, division)
		if err != nil {
			return nil, 0, err
		}
		for _, person := range people {
			names[person.AccountID] = person.FullName
		}
	}
	if search != "" {
		filter["$or"] = monitoringNameFilter(names, search)
	}
	pipeline := mongo.Pipeline{
		catalogStage("$match", filter),
		catalogStage("$project", projection),
		catalogStage("$facet", bson.M{
			"totals": mongo.Pipeline{catalogStage("$count", "total")},
			"items": mongo.Pipeline{
				catalogStage("$sort", order),
				catalogStage("$skip", offset), catalogStage("$limit", limit),
			},
		}),
	}
	var page struct {
		Items  []monitoringRow         `bson:"items"`
		Totals []struct{ Total int64 } `bson:"totals"`
	}
	if err := s.Store.monitoringAggregate(r, pipeline, &page); err != nil {
		return nil, 0, err
	}
	var total int64
	if len(page.Totals) != 0 {
		total = page.Totals[0].Total
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, row := range page.Items {
		items = append(items, row.item(names[row.AccountID], submitted, now))
	}
	return map[string]any{"items": items, "total": total, "limit": limit, "offset": offset}, 200, nil
}
