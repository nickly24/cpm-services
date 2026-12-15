package homework

import (
	"database/sql"
	"net/http"
	"strings"
	"time"
)

var adminStatusSQL = map[string]string{
	"all":    "1=1",
	"hidden": "h.published=0",
	"active": "h.published=1 AND h.deadline>=?",
	"ended":  "h.published=1 AND h.deadline<?",
}

// Use the same ordered catalogue as the staff cursor endpoint. The count and
// page must see the same set even when someone publishes or deletes a task.
func (s *Server) adminAssignments(r *http.Request, a Actor, d int64) (any, int, error) {
	if !a.Can("assignments", false) {
		return nil, 0, denied
	}
	q, err := parseCatalogPage(r, adminStatusSQL)
	if err != nil {
		return nil, 0, err
	}
	base := ` FROM hw_assignments h JOIN hw_types t ON t.id=h.type_id AND t.organization_id=h.organization_id AND t.division_id=h.division_id
 WHERE h.organization_id=? AND h.division_id=? AND h.deleted_at IS NULL AND ` + adminStatusSQL[q.Status]
	args := []any{a.OrganizationID, d}
	if q.Status == "active" || q.Status == "ended" {
		args = append(args, time.Now().In(moscow).Format(time.DateOnly))
	}
	if q.Type != "" && q.Type != "all" {
		base += " AND t.name=?"
		args = append(args, q.Type)
	}
	if q.Search != "" {
		literal := strings.NewReplacer("=", "==", "%", "=%", "_", "=_").Replace(q.Search)
		base += " AND h.name LIKE ? ESCAPE '='"
		args = append(args, "%"+literal+"%")
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var total int64
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*)"+base, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := int64(q.Limit)
	pages := max(int64(1), (total+limit-1)/limit)
	current := min(int64(q.Page), pages)
	rows, err := list(ctx, tx, "SELECT h.id,h.name,h.type_id,t.name type_name,h.deadline,h.published,h.created_at"+base+" ORDER BY h.id LIMIT ? OFFSET ?", append(args, limit, (current-1)*limit)...)
	if err != nil {
		return nil, 0, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return map[string]any{"items": rows, "pagination": map[string]any{"current_page": current, "total_pages": pages, "total_items": total, "items_per_page": q.Limit}}, 200, nil
}
