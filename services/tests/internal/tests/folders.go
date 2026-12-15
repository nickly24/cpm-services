package tests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// A division owns a small filing plan. It does not change test revisions,
// published content, other placements, attempts or rating inputs.
type folderPlan struct {
	ID        string    `bson:"_id"`
	Revision  int64     `bson:"revision"`
	Folders   []Folder  `bson:"folders"`
	UpdatedBy int64     `bson:"updated_by"`
	UpdatedAt time.Time `bson:"updated_at"`
}
type Folder struct {
	ID        bson.ObjectID   `json:"id" bson:"_id"`
	Direction int64           `json:"direction_id" bson:"direction_id"`
	Title     string          `json:"title" bson:"title"`
	Color     int             `json:"color" bson:"color"`
	Tests     []bson.ObjectID `json:"-" bson:"tests"`
	Count     int             `json:"count" bson:"-"`
}
type FolderCommand struct {
	Revision  int64           `json:"revision"`
	Direction int64           `json:"direction_id"`
	Action    string          `json:"action"`
	ID        string          `json:"folder_id"`
	Title     string          `json:"title"`
	Color     int             `json:"color"`
	Tests     []bson.ObjectID `json:"test_ids"`
}
type FolderResult struct {
	Revision int64 `json:"revision"`
}
type folderRow struct {
	ID        bson.ObjectID `bson:"_id"`
	Direction int64         `bson:"direction_id"`
}
type DirectionCount struct {
	ID    int64 `json:"id"`
	Count int   `json:"count"`
}
type Navigation struct {
	Revision   int64            `json:"revision"`
	Directions []DirectionCount `json:"directions"`
	Folders    []Folder         `json:"folders"`
}

func (s *Store) plans() *mongo.Collection {
	return s.Collection.Database().Collection("test_folders_v1")
}
func (s *Store) plan(ctx context.Context, org, d int64) (*folderPlan, error) {
	p := &folderPlan{ID: fmt.Sprintf("%d:%d", org, d)}
	err := s.plans().FindOne(ctx, bson.M{"_id": p.ID}).Decode(p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return p, nil
	}
	return p, err
}
func (s *Server) changeFolder(r *http.Request, a Actor, d int64) (any, int, error) {
	if !a.Can(true) || !a.InDivision(d) {
		return nil, 0, denied
	}
	var c FolderCommand
	if err := decode(r, &c); err != nil {
		return nil, 0, err
	}
	if c.Direction < 1 && c.Direction != complexDirectionID || c.Revision < 0 || len(c.Tests) > 500 {
		return nil, 0, bad("invalid_folder")
	}
	ctx := r.Context()
	p, err := s.Store.plan(ctx, a.OrganizationID, d)
	if err != nil {
		return nil, 0, err
	}
	if p.Revision != c.Revision {
		return nil, 0, conflict("folders_changed")
	}
	if c.Action == "create" || c.Action == "move" {
		refs, e := s.testReferences(ctx, a.OrganizationID, []int64{d}, c.Direction)
		if e != nil {
			return nil, 0, e
		}
		if refs.Direction == nil || !refs.Direction.Active {
			return nil, 0, conflict("direction_archived")
		}
	}
	if len(c.Tests) > 0 {
		// Match only tests actually placed here. Never accept a reference from
		// the bank, another direction, or another organisation.
		filter := bson.M{"_id": bson.M{"$in": c.Tests}, "organization_id": a.OrganizationID, "direction_id": c.Direction, "placements.division_id": d, "is_archived": false}
		n, e := s.Store.Collection.CountDocuments(ctx, filter)
		if e != nil {
			return nil, 0, e
		}
		if n < int64(len(c.Tests)) {
			delete(filter, "placements.division_id")
			delete(filter, "is_archived")
			filter["division_id"] = d
			filter["is_deleted"] = false
			extra, e := s.Store.External().CountDocuments(ctx, filter)
			if e != nil {
				return nil, 0, e
			}
			n += extra
		}
		if n != int64(len(c.Tests)) {
			return nil, 0, bad("invalid_folder_tests")
		}
	}
	if err = p.apply(c); err != nil {
		return nil, 0, err
	}
	p.UpdatedAt = time.Now().UTC()
	p.UpdatedBy = a.AccountID
	p.Revision++
	if c.Revision == 0 {
		_, err = s.Store.plans().InsertOne(ctx, p)
		if mongo.IsDuplicateKeyError(err) {
			return nil, 0, conflict("folders_changed")
		}
	} else {
		result, e := s.Store.plans().ReplaceOne(ctx, bson.M{"_id": p.ID, "revision": c.Revision}, p)
		if e != nil {
			return nil, 0, e
		}
		if result.MatchedCount != 1 {
			return nil, 0, conflict("folders_changed")
		}
	}
	if err != nil {
		return nil, 0, err
	}
	return FolderResult{p.Revision}, 200, nil
}
func (p *folderPlan) apply(c FolderCommand) error {
	pos := -1
	c.Title = strings.TrimSpace(c.Title)
	for i, f := range p.Folders {
		if f.Direction != c.Direction {
			continue
		}
		if f.ID.Hex() == c.ID {
			pos = i
		} else if (c.Action == "create" || c.Action == "edit") && strings.EqualFold(f.Title, c.Title) {
			return conflict("folder_name_taken")
		}
	}
	if c.ID != "" && pos < 0 {
		return missing
	}
	switch c.Action {
	case "delete":
		if pos < 0 || len(c.Tests) > 0 {
			return bad("invalid_folder")
		}
		p.Folders = slices.Delete(p.Folders, pos, pos+1)
		return nil
	case "create", "edit":
		if !validText(c.Title, 80, true) || strings.EqualFold(c.Title, "Без папки") || c.Color < 0 || c.Color > 4 {
			return bad("invalid_folder")
		}
		if c.Action == "create" {
			if c.ID != "" {
				return bad("invalid_folder")
			}
			pos = len(p.Folders)
			p.Folders = append(p.Folders, Folder{ID: bson.NewObjectID(), Direction: c.Direction})
		} else if pos < 0 || len(c.Tests) > 0 {
			return bad("invalid_folder")
		}
		p.Folders[pos].Title = c.Title
		p.Folders[pos].Color = c.Color
	case "move":
		if len(c.Tests) == 0 {
			return bad("invalid_folder_tests")
		}
	default:
		return bad("invalid_folder_action")
	}
	if len(c.Tests) > 0 {
		moved := make(map[bson.ObjectID]bool, len(c.Tests))
		for _, id := range c.Tests {
			if moved[id] || id.IsZero() {
				return bad("invalid_folder_tests")
			}
			moved[id] = true
		}
		for i, f := range p.Folders {
			p.Folders[i].Tests = slices.DeleteFunc(f.Tests, func(id bson.ObjectID) bool { return moved[id] })
		}
		if pos >= 0 {
			p.Folders[pos].Tests = append(p.Folders[pos].Tests, c.Tests...)
		}
	}
	return nil
}

type folderFilter struct {
	plan    *folderPlan
	members map[folderRow]int
	match   bson.M
}

func (s *Server) folderFilter(r *http.Request, a Actor, d int64, online bson.M) (*folderFilter, error) {
	q := r.URL.Query()
	if q.Get("folders") != "1" {
		return nil, nil
	}
	plan, err := s.Store.plan(r.Context(), a.OrganizationID, d)
	if err != nil {
		return nil, err
	}
	f := &folderFilter{plan: plan, members: map[folderRow]int{}}
	dir, _ := online["direction_id"].(int64)
	target := q.Get("folder_id")
	if target != "" && dir == 0 {
		return nil, bad("direction_required")
	}
	ids := []bson.ObjectID{}
	for i, g := range plan.Folders {
		if dir != 0 && g.Direction != dir {
			continue
		}
		for _, id := range g.Tests {
			f.members[folderRow{id, g.Direction}] = i
		}
		if target == "none" || target == g.ID.Hex() {
			ids = append(ids, g.Tests...)
		}
	}
	if target != "" {
		op := "$in"
		if target == "none" {
			op = "$nin"
		} else if _, err := bson.ObjectIDFromHex(target); err != nil {
			return nil, bad("invalid_folder")
		}
		f.match = bson.M{"_id": bson.M{op: ids}}
	}
	return f, nil
}

// Count the already-authorized, filtered rows before folder selection and
// pagination. Only two identifiers per match are read by the owner service.
func (f *folderFilter) facet(facets bson.M, selected mongo.Pipeline) bson.D {
	if f != nil {
		if f.match != nil {
			for _, k := range []string{"items", "totals"} {
				facets[k] = append(mongo.Pipeline{catalogStage("$match", f.match)}, facets[k].(mongo.Pipeline)...)
			}
		}
		facets["navigation"] = append(selected, catalogStage("$project", bson.M{"_id": 1, "direction_id": 1}))
	}
	return catalogStage("$facet", facets)
}
func (f *folderFilter) name(id bson.ObjectID, dir int64) string {
	if f != nil {
		if i, ok := f.members[folderRow{id, dir}]; ok {
			return f.plan.Folders[i].Title
		}
	}
	return ""
}
func (f *folderFilter) view(rows []folderRow, admin bool, dir any) *Navigation {
	if f == nil {
		return nil
	}
	nav := &Navigation{Revision: f.plan.Revision, Directions: []DirectionCount{}, Folders: []Folder{}}
	totals := map[int64]int{}
	counts := make([]int, len(f.plan.Folders))
	for _, row := range rows {
		totals[row.Direction]++
		if i, ok := f.members[row]; ok {
			counts[i]++
		}
	}
	for id, n := range totals {
		nav.Directions = append(nav.Directions, DirectionCount{id, n})
	}
	slices.SortFunc(nav.Directions, func(a, b DirectionCount) int { return int(a.ID - b.ID) })
	for i, g := range f.plan.Folders {
		if counts[i] == 0 && (!admin || dir != g.Direction) {
			continue
		}
		g.Count = counts[i]
		g.Tests = nil
		nav.Folders = append(nav.Folders, g)
	}
	return nav
}
