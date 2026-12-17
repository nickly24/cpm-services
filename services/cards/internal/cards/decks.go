package cards

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A submission is a separate row. Neither editing nor deleting the original
// can change the copy a reviewer saw or the progress of other students.
type DeckItem struct {
	ID       int64  `json:"id"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
}
type DeckInput struct {
	Action    string     `json:"action"`
	ID        int64      `json:"id"`
	Revision  int64      `json:"expected_revision"`
	Name      string     `json:"name"`
	Wall      string     `json:"wall"`
	Cards     []DeckItem `json:"cards"`
	Signed    bool       `json:"signed"`
	Direction int64      `json:"direction_id"`
	Reason    string     `json:"reason"`
}
type Deck struct {
	ID              int64     `json:"id"`
	Revision        int64     `json:"revision"`
	State           string    `json:"state"`
	Name            string    `json:"name"`
	Wall            string    `json:"wall"`
	Direction       int64     `json:"direction_id"`
	Division        int64     `json:"division_id"`
	Sender          string    `json:"sender,omitempty"`
	Author          string    `json:"author,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	Sent            time.Time `json:"sent"`
	RequestID       int64     `json:"request_id,omitempty"`
	RequestState    string    `json:"request_state,omitempty"`
	RequestRevision int64     `json:"request_revision,omitempty"`
	PublishedIn     int64     `json:"published_in,omitempty"`
	Stats           Stats     `json:"stats"`
	Cards           []Card    `json:"cards,omitempty"`
}

func division(a Actor) int64 {
	if a.DivisionID == nil {
		return 0
	}
	return *a.DivisionID
}
func deckAccess(a Actor) (string, []any, error) {
	div := division(a)
	if a.Role == "student" && div > 0 {
		return "d.division_id=? AND ((d.account_id=? AND d.state='private') OR d.state='live')", []any{div, a.AccountID}, nil
	}
	if !a.Can(false) {
		return "", nil, denied
	}
	if div > 0 {
		return "d.division_id=? AND d.state IN ('pending','revise','live')", []any{div}, nil
	}
	if a.OrganizationAdmin && a.Role == "admin" {
		return "d.state IN ('pending','revise','live')", nil, nil
	}
	return "", nil, denied
}
func (s *Server) decks(r *http.Request, a Actor, scope Scope) (any, error) {
	where, params, e := deckAccess(a)
	if e != nil {
		return nil, e
	}
	args := append([]any{a.OrganizationID}, params...)
	detail := r.PathValue("deck") != ""
	body := "NULL"
	if detail {
		id, e := number(r.PathValue("deck"))
		if e != nil {
			return nil, e
		}
		where += " AND d.id=?"
		args = append(args, id)
		body = "d.items"
	}
	progress := map[string]string{}
	if a.Role == "student" {
		q := "SELECT card_ref,fingerprint FROM cards_progress_v1 WHERE account_id=? AND organization_id=? AND section_kind='deck'"
		values := []any{a.AccountID, a.OrganizationID}
		if detail {
			q += " AND section_ref=?"
			values = append(values, r.PathValue("deck"))
		}
		rows, e := s.DB.QueryContext(r.Context(), q, values...)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			var k, v string
			if e = rows.Scan(&k, &v); e != nil {
				rows.Close()
				return nil, e
			}
			progress[k] = v
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return nil, e
		}
	}
	rows, e := s.DB.QueryContext(r.Context(), `SELECT d.id,d.revision,d.state,d.name,d.wall,d.direction_id,d.division_id,
 d.sender,d.signed_by_author,d.reason,d.created_at,COALESCE(t.id,0),COALESCE(t.state,''),COALESCE(t.revision,0),COALESCE(t.direction_id,0),COALESCE(t.reason,''),d.fingerprints,`+body+`
 FROM cards_decks_v1 d LEFT JOIN cards_decks_v1 t ON t.id=d.latest_id AND t.source_id=d.id AND t.organization_id=d.organization_id AND t.division_id=d.division_id AND t.account_id=d.account_id AND t.state<>'closed'
 WHERE d.organization_id=? AND `+where+" ORDER BY d.id DESC", args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []Deck{}
	for rows.Next() {
		var d Deck
		var raw, hashes []byte
		var signed bool
		var note string
		if e = rows.Scan(&d.ID, &d.Revision, &d.State, &d.Name, &d.Wall, &d.Direction, &d.Division, &d.Sender, &signed, &d.Reason, &d.Sent, &d.RequestID, &d.RequestState, &d.RequestRevision, &d.PublishedIn, &note, &hashes, &raw); e != nil {
			return nil, e
		}
		if d.State == "live" && !scope.Allows(d.Direction) {
			continue
		}
		if signed {
			d.Author = d.Sender
		}
		if a.Role == "student" {
			d.Sender = ""
			d.Reason = note
		}
		var fp map[string]string
		if e = json.Unmarshal(hashes, &fp); e != nil {
			return nil, e
		}
		d.Stats.Total = len(fp)
		for k, v := range fp {
			if previous, ok := progress[fmt.Sprintf("deck:%d:%s", d.ID, k)]; ok {
				if previous == v {
					d.Stats.Learned++
				} else {
					d.Stats.Changed++
				}
			}
		}
		d.Stats.Unlearned = d.Stats.Total - d.Stats.Learned - d.Stats.Changed
		if d.Stats.Total > 0 {
			d.Stats.Percent = (100*d.Stats.Learned + d.Stats.Total/2) / d.Stats.Total
		}
		if detail {
			d.Cards, e = deckCards(d.ID, raw)
			if e != nil {
				return nil, e
			}
		}
		list = append(list, d)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if detail {
		if len(list) == 0 {
			return nil, missing
		}
		return list[0], nil
	}
	return map[string]any{"decks": list, "directions": scope.Directions, "can_edit": a.Can(true)}, nil
}
func deckCards(id int64, raw []byte) ([]Card, error) {
	var items []DeckItem
	if e := json.Unmarshal(raw, &items); e != nil {
		return nil, e
	}
	out := make([]Card, len(items))
	for i, c := range items {
		out[i] = Card{ID: c.ID, Ref: fmt.Sprintf("deck:%d:%d", id, c.ID), Question: c.Question, Answer: c.Answer, Order: int64(i), Fingerprint: fingerprint(c.Question, c.Answer), Status: "unlearned"}
	}
	return out, nil
}
func studyDeck(ctx context.Context, q querier, a Actor, scope Scope, ref string, lock bool) (View, error) {
	var v View
	id, e := number(ref)
	if e != nil || strconv.FormatInt(id, 10) != ref {
		return v, missing
	}
	if a.Role != "student" {
		return v, denied
	}
	clause, args, e := deckAccess(a)
	if e != nil {
		return v, e
	}
	var raw []byte
	var state string
	query := "SELECT d.state,d.name,d.direction_id,d.items FROM cards_decks_v1 d WHERE d.organization_id=? AND d.id=? AND " + clause
	if lock {
		query += " FOR UPDATE"
	}
	if e = q.QueryRowContext(ctx, query, append([]any{a.OrganizationID, id}, args...)...).Scan(&state, &v.Name, &v.DirectionID, &raw); e != nil {
		return v, e
	}
	if state == "live" && !scope.Allows(v.DirectionID) {
		return v, missing
	}
	v.Cards, e = deckCards(id, raw)
	return v, e
}

var wallPattern = regexp.MustCompile(`^w1-([0-9]|1[0-9]|2[0-3])-([0-9]|1[0-5])$`)

func encodeItems(in DeckInput, old []byte, seq int64) ([]byte, []byte, int64, error) {
	if !validText(in.Name, 160) || !wallPattern.MatchString(in.Wall) || len(in.Cards) == 0 || len(in.Cards) > 500 {
		return nil, nil, 0, bad("invalid_deck")
	}
	valid := map[int64]bool{}
	if old != nil {
		var items []DeckItem
		if e := json.Unmarshal(old, &items); e != nil {
			return nil, nil, 0, e
		}
		for _, c := range items {
			valid[c.ID] = true
		}
	}
	hashes := map[int64]string{}
	for i := range in.Cards {
		c := &in.Cards[i]
		c.Question = strings.TrimSpace(c.Question)
		c.Answer = strings.TrimSpace(c.Answer)
		if !validText(c.Question, 4000) || !validText(c.Answer, 8000) {
			return nil, nil, 0, bad("invalid_card")
		}
		if c.ID == 0 {
			seq++
			c.ID = seq
		} else if !valid[c.ID] {
			return nil, nil, 0, bad("invalid_card_id")
		} else {
			delete(valid, c.ID)
		}
		hashes[c.ID] = fingerprint(c.Question, c.Answer)
	}
	items, e := json.Marshal(in.Cards)
	if e != nil {
		return nil, nil, 0, e
	}
	if len(items) > 2<<20 {
		return nil, nil, 0, bad("deck_too_large")
	}
	digest, e := json.Marshal(hashes)
	return items, digest, seq, e
}
func displayName(full string) string {
	parts := strings.Fields(full)
	if len(parts) < 2 {
		return strings.Join(parts, " ")
	}
	return parts[1] + " " + string([]rune(parts[0])[0]) + "."
}
func (s *Server) deckCommand(r *http.Request, a Actor, scope Scope) (any, error) {
	var in DeckInput
	if e := decode(r, &in); e != nil {
		return nil, e
	}
	div := division(a)
	review := in.Action == "publish" || in.Action == "revise"
	if review {
		if !a.Can(true) || div == 0 && !a.OrganizationAdmin {
			return nil, denied
		}
		if in.Action == "publish" && (in.Direction < 1 || !scope.Allows(in.Direction)) {
			return nil, missing
		}
		if in.Action == "revise" && !validText(in.Reason, 1500) {
			return nil, bad("reason_required")
		}
	} else if a.Role != "student" || div <= 0 {
		return nil, denied
	}
	if in.Action != "create" && (in.ID <= 0 || in.Revision <= 0) {
		return nil, bad("revision_required")
	}
	if r.Header.Get("Idempotency-Key") == "" {
		return nil, bad("invalid_idempotency_key")
	}
	ctx := r.Context()
	// Direction zero is the private workspace, only for this command's replay.
	replay := Scope{OrganizationID: a.OrganizationID, Directions: append([]Direction{{}}, scope.Directions...)}
	return s.command(r, a, replay, fmt.Sprintf("deck:%s:%d", in.Action, div), in, func(tx *sql.Tx) (any, int64, error) {
		ok := func(id int64) (any, int64, error) { return map[string]any{"id": id}, 0, nil }
		if review || in.Action == "withdraw" {
			var author, unit, rev int64
			var state string
			e := tx.QueryRowContext(ctx, "SELECT account_id,division_id,state,revision FROM cards_decks_v1 WHERE organization_id=? AND id=? FOR UPDATE", a.OrganizationID, in.ID).Scan(&author, &unit, &state, &rev)
			if e != nil {
				return nil, 0, e
			}
			if (div != 0 && div != unit) || (!review && author != a.AccountID) {
				return nil, 0, missing
			}
			if state != "pending" || rev != in.Revision {
				return nil, 0, conflict
			}
			result, reason, direction := "closed", "", int64(0)
			if in.Action == "revise" {
				result = "revise"
				reason = strings.TrimSpace(in.Reason)
			}
			if in.Action == "publish" {
				result = "live"
				direction = in.Direction
			}
			_, e = tx.ExecContext(ctx, "UPDATE cards_decks_v1 SET state=?,reason=?,direction_id=?,revision=revision+1,reviewer_id=?,decided_at=CURRENT_TIMESTAMP WHERE id=?", result, reason, direction, a.AccountID, in.ID)
			if e != nil {
				return nil, 0, e
			}
			return ok(in.ID)
		}
		var rev, seq int64
		var old []byte
		var latest sql.NullInt64
		if in.Action != "create" {
			e := tx.QueryRowContext(ctx, "SELECT revision,items,sequence_no,latest_id FROM cards_decks_v1 WHERE organization_id=? AND division_id=? AND account_id=? AND state='private' AND id=? FOR UPDATE", a.OrganizationID, div, a.AccountID, in.ID).Scan(&rev, &old, &seq, &latest)
			if e != nil {
				return nil, 0, e
			}
			if rev != in.Revision {
				return nil, 0, conflict
			}
		}
		switch in.Action {
		case "create", "save":
			items, hashes, n, e := encodeItems(in, old, seq)
			if e != nil {
				return nil, 0, e
			}
			if in.Action == "create" {
				res, e := tx.ExecContext(ctx, "INSERT INTO cards_decks_v1 (organization_id,division_id,account_id,state,name,wall,items,fingerprints,sequence_no) VALUES(?,?,?,'private',?,?,?,?,?)", a.OrganizationID, div, a.AccountID, strings.TrimSpace(in.Name), in.Wall, items, hashes, n)
				if e != nil {
					return nil, 0, e
				}
				id, e := res.LastInsertId()
				if e != nil {
					return nil, 0, e
				}
				return ok(id)
			}
			_, e = tx.ExecContext(ctx, "UPDATE cards_decks_v1 SET name=?,wall=?,items=?,fingerprints=?,sequence_no=?,revision=revision+1 WHERE id=?", strings.TrimSpace(in.Name), in.Wall, items, hashes, n, in.ID)
			if e != nil {
				return nil, 0, e
			}
			return ok(in.ID)
		case "submit":
			if latest.Valid {
				var state string
				if e := tx.QueryRowContext(ctx, "SELECT state FROM cards_decks_v1 WHERE id=? AND source_id=? FOR UPDATE", latest.Int64, in.ID).Scan(&state); e != nil {
					return nil, 0, e
				}
				if state != "revise" && state != "closed" {
					return nil, 0, conflict
				}
			}
			name := displayName(a.FullName)
			if !validText(name, 160) {
				name = "Ученик"
			}
			res, e := tx.ExecContext(ctx, `INSERT INTO cards_decks_v1 (organization_id,division_id,account_id,source_id,state,name,wall,items,fingerprints,sequence_no,sender,signed_by_author)
    SELECT organization_id,division_id,account_id,id,'pending',name,wall,items,fingerprints,sequence_no,?,? FROM cards_decks_v1 WHERE id=?`, name, in.Signed, in.ID)
			if e != nil {
				return nil, 0, e
			}
			id, e := res.LastInsertId()
			if e != nil {
				return nil, 0, e
			}
			_, e = tx.ExecContext(ctx, "UPDATE cards_decks_v1 SET latest_id=?,revision=revision+1 WHERE id=?", id, in.ID)
			if e != nil {
				return nil, 0, e
			}
			return ok(id)
		case "delete":
			if _, e := tx.ExecContext(ctx, "DELETE FROM cards_decks_v1 WHERE source_id=? AND organization_id=? AND division_id=? AND state<>'live'", in.ID, a.OrganizationID, div); e != nil {
				return nil, 0, e
			}
			for _, table := range []string{"cards_progress_v1", "cards_settings_v1"} {
				if _, e := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE organization_id=? AND account_id=? AND section_kind='deck' AND section_ref=?", a.OrganizationID, a.AccountID, strconv.FormatInt(in.ID, 10)); e != nil {
					return nil, 0, e
				}
			}
			if _, e := tx.ExecContext(ctx, "DELETE FROM cards_decks_v1 WHERE id=?", in.ID); e != nil {
				return nil, 0, e
			}
			return ok(in.ID)
		}
		return nil, 0, bad("invalid_action")
	})
}
