package homework

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type rosterQuery struct {
	view, search, status string
	group, after         int64
	limit, offset        int
}

func parseRoster(r *http.Request) (rosterQuery, error) {
	v := r.URL.Query()
	q := rosterQuery{view: v.Get("view"), search: strings.ToLower(v.Get("search")), status: v.Get("status")}
	for _, k := range []string{"view", "group_id", "search", "status", "after", "offset", "limit"} {
		if len(v[k]) > 1 {
			return q, bad("invalid_filter")
		}
	}
	switch q.view {
	case "", "compact", "summary":
	default:
		return q, bad("invalid_view")
	}
	switch q.status {
	case "", "all":
		q.status = "all"
	case "submitted", "overdue", "in_progress", "not_started":
	default:
		return q, bad("invalid_status")
	}
	var err error
	if q.group, err = queryID(r, "group_id"); err != nil {
		return q, err
	}
	if q.limit, q.after, err = page(r); err != nil {
		return q, err
	}
	if q.view != "" && v.Has("after") || q.view == "summary" && v.Has("limit") {
		return q, bad("invalid_pagination")
	}
	if v.Has("offset") {
		q.offset, err = strconv.Atoi(v.Get("offset"))
		if q.view != "compact" || err != nil || q.offset < 0 {
			return q, bad("invalid_pagination")
		}
	}
	return q, nil
}

// Core is authoritative for membership, names and current group access. Neither
// grades of former members nor records outside the proctor's group count.
func (q rosterQuery) members(a Actor, ref References) []Member {
	members := make([]Member, 0, len(ref.Members))
	for _, m := range ref.Members {
		if m.Role != "student" || !a.Access(m) || q.group > 0 && (m.GroupID == nil || *m.GroupID != q.group) || q.search != "" && !strings.Contains(strings.ToLower(m.FullName), q.search) {
			continue
		}
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool { return members[i].AccountID < members[j].AccountID })
	return members
}

func (q rosterQuery) page(members []Member) ([]Member, bool) {
	start := min(q.offset, len(members))
	if q.after > 0 {
		start = sort.Search(len(members), func(i int) bool { return members[i].AccountID > q.after })
	}
	end := min(start+q.limit, len(members))
	return members[start:end], end < len(members)
}

func rosterParams(id int64, members []Member) (string, []any) {
	args := make([]any, 1, len(members)+1)
	args[0] = id
	for _, m := range members {
		args = append(args, m.AccountID)
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?,", len(members)), ",") + ")", args
}

func (s *Server) rosterSummary(ctx context.Context, h map[string]any, members []Member, status string, late bool) (any, int, error) {
	var recorded, submitted, score int
	if len(members) > 0 {
		ids, args := rosterParams(num(h["id"]), members)
		// A cleared manual grade (status=0) counts as recorded but not submitted.
		err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN status=1 THEN 1 END),
			COALESCE(SUM(CASE WHEN status=1 THEN result END),0)
			FROM hw_results WHERE assignment_id=? AND account_id IN `+ids, args...).Scan(&recorded, &submitted, &score)
		if err != nil {
			return nil, 0, err
		}
	}
	pending := len(members) - submitted
	if status == "not_started" {
		pending = len(members) - recorded
	}
	if status == "submitted" || status == "overdue" && !late || status == "in_progress" && late {
		pending = 0
	}
	if status != "all" && status != "submitted" {
		submitted = 0
	}
	var average any
	if submitted > 0 {
		average = float64(score) / float64(submitted)
	}
	overdue := 0
	if late {
		overdue = pending
	}
	return map[string]any{"homework": h, "analytics": map[string]any{
		"total_students": submitted + pending, "submitted": submitted, "in_progress": pending - overdue,
		"overdue": overdue, "average_score": average,
	}}, 200, nil
}

// The caller chooses only fixed projections. The assignment has already passed
// organization, division and deletion checks, and membership comes from Core.
func (s *Server) rosterRows(ctx context.Context, id int64, members []Member, query string) (map[int64]map[string]any, error) {
	byAccount := make(map[int64]map[string]any, len(members))
	if len(members) == 0 {
		return byAccount, nil
	}
	ids, args := rosterParams(id, members)
	rows, err := list(ctx, s.DB, query+ids, args...)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		byAccount[num(row["account_id"])] = row
		delete(row, "account_id")
	}
	return byAccount, nil
}

const rosterResults = "SELECT account_id,id,status,result,date_pass FROM hw_results WHERE assignment_id=? AND account_id IN "
const rosterStates = "SELECT account_id,state FROM hw_submissions WHERE assignment_id=? AND account_id IN "
const rosterSubmissions = `SELECT s.account_id,s.id,s.state,s.submitted_at_utc,s.revision_count,s.revision_comment,s.reviewer_account_id,
	s.current_file_id,f.id file_id,f.size_bytes,f.page_count,f.created_at
	FROM hw_submissions s LEFT JOIN hw_files f ON f.id=s.current_file_id AND f.submission_id=s.id
	WHERE s.assignment_id=? AND s.account_id IN `

func (s *Server) assignmentStudents(r *http.Request, a Actor, d int64, ref References) (any, int, error) {
	if a.Role != "proctor" && !a.Can("assignments", false) {
		return nil, 0, denied
	}
	n, err := id(r, "assignment")
	if err != nil {
		return nil, 0, err
	}
	q, err := parseRoster(r)
	if err != nil {
		return nil, 0, err
	}
	ctx := r.Context()
	h, err := s.assignment(ctx, s.DB, a, d, n, false)
	if err != nil {
		return nil, 0, err
	}
	members := q.members(a, ref)
	deadline := stamp(h["deadline"]).Format(time.DateOnly)
	late := deadline < time.Now().In(moscow).Format(time.DateOnly)
	if q.view == "summary" {
		return s.rosterSummary(ctx, h, members, q.status, late)
	}

	// On the usual unfiltered path, restrict BOTH result and submission reads
	// to this page. A status filter needs grades first to compute the exact total.
	var results map[int64]map[string]any
	if q.status != "all" {
		results, err = s.rosterRows(ctx, n, members, rosterResults)
		if err != nil {
			return nil, 0, err
		}
		filtered := members[:0]
		for _, m := range members {
			result := results[m.AccountID]
			done := num(result["status"]) == 1
			if q.status == "submitted" && !done || q.status == "overdue" && (done || !late) || q.status == "in_progress" && (done || late) || q.status == "not_started" && result != nil {
				continue
			}
			filtered = append(filtered, m)
		}
		members = filtered
	}
	total := len(members)
	page, more := q.page(members)
	if results == nil {
		results, err = s.rosterRows(ctx, n, page, rosterResults)
		if err != nil {
			return nil, 0, err
		}
	}
	query := rosterStates
	var limits Settings
	if q.view == "" && len(page) > 0 {
		query = rosterSubmissions
		limits, err = s.settings(ctx, s.DB, d)
		if err != nil {
			return nil, 0, err
		}
	}
	subs, err := s.rosterRows(ctx, n, page, query)
	if err != nil {
		return nil, 0, err
	}
	items := make([]map[string]any, 0, len(page))
	var cursor any
	for _, m := range page {
		item := map[string]any{"account_id": m.AccountID, "full_name": m.FullName, "group_id": m.GroupID, "group_name": m.GroupName}
		sub, result := subs[m.AccountID], results[m.AccountID]
		if q.view == "compact" {
			item["submission_state"] = "none"
			if visibleSubmission(a, sub) {
				item["submission_state"] = sub["state"]
			}
			item["legacy_result"] = result
		} else {
			// Only students can see drafts and active jobs. The journal is staff-only.
			item["workspace"], err = workspaceView(a, ref, h, sub, result, nil, limits, func(id int64) (any, error) {
				if id == 0 {
					return nil, nil
				}
				if num(sub["file_id"]) != id {
					return nil, missing
				}
				file := map[string]any{"id": id, "size_bytes": sub["size_bytes"], "page_count": sub["page_count"], "created_at": sub["created_at"]}
				return namedFile(file, sub, h, m), nil
			})
			if err != nil {
				return nil, 0, err
			}
		}
		items = append(items, item)
		cursor = m.AccountID
	}
	if q.view == "compact" {
		return map[string]any{"items": items, "total": total, "has_more": more, "limit": q.limit, "offset": q.offset, "deadline": deadline}, 200, nil
	}
	return map[string]any{"items": items, "total": total, "has_more": more, "next_cursor": cursor}, 200, nil
}
