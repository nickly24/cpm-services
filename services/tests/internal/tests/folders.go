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
	ID        bson.ObjectID `json:"id" bson:"_id"`
	Direction int64         `json:"direction_id" bson:"direction_id"`
	Title     string        `json:"title" bson:"title"`
	Color     int           `json:"color" bson:"color"`
	Count     int           `json:"count" bson:"-"`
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
	Key struct {
		Direction int64  `bson:"direction"`
		Folder    string `bson:"folder"`
	} `bson:"_id"`
	Count int `bson:"count"`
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
	session, err := s.Store.Collection.Database().Client().StartSession()
	if err != nil {
		return nil, 0, err
	}
	defer session.EndSession(ctx)
	if err = p.apply(c); err != nil {
		return nil, 0, err
	}
	if c.Action == "create" {
		c.ID = p.Folders[len(p.Folders)-1].ID.Hex()
	}
	p.UpdatedAt = time.Now().UTC()
	p.UpdatedBy = a.AccountID
	p.Revision++
	_, err = session.WithTransaction(ctx, func(ctx context.Context) (any, error) {
		return nil, s.Store.writePlan(ctx, a.OrganizationID, d, p, c)
	})
	if err != nil {
		return nil, 0, err
	}
	return FolderResult{p.Revision}, 200, nil
}

// Each assignment has its own indexed key. Moving a test never reads the
// other members of a folder. The revision and the batch commit together.
func (s *Store) writePlan(ctx context.Context, org, d int64, p *folderPlan, c FolderCommand) error {
	if len(c.Tests) > 0 {
		// Match only tests actually placed here. Never accept a reference from
		// the bank, another direction, or another organisation.
		filter := bson.M{"_id": bson.M{"$in": c.Tests}, "organization_id": org, "direction_id": c.Direction, "placements.division_id": d, "is_archived": false}
		n, e := s.Collection.CountDocuments(ctx, filter)
		if e != nil {
			return e
		}
		if n < int64(len(c.Tests)) {
			delete(filter, "placements.division_id")
			delete(filter, "is_archived")
			filter["division_id"] = d
			filter["is_deleted"] = false
			extra, e := s.External().CountDocuments(ctx, filter)
			if e != nil {
				return e
			}
			n += extra
		}
		if n != int64(len(c.Tests)) {
			return bad("invalid_folder_tests")
		}
	}
	coll := s.plans()
	if c.Revision == 0 {
		_, err := coll.InsertOne(ctx, p)
		if mongo.IsDuplicateKeyError(err) {
			return conflict("folders_changed")
		}
		if err != nil {
			return err
		}
	} else {
		result, err := coll.ReplaceOne(ctx, bson.M{"_id": p.ID, "revision": c.Revision}, p)
		if err != nil {
			return err
		}
		if result.MatchedCount != 1 {
			return conflict("folders_changed")
		}
	}
	prefix := fmt.Sprintf("%s:%d:", p.ID, c.Direction)
	if c.Action == "delete" {
		_, err := coll.DeleteMany(ctx, bson.M{"_id": bson.Regex{Pattern: "^" + prefix}, "folder": c.ID})
		return err
	}
	if len(c.Tests) == 0 {
		return nil
	}
	writes := make([]mongo.WriteModel, 0, len(c.Tests))
	for _, test := range c.Tests {
		key := bson.M{"_id": prefix + test.Hex()}
		if c.ID == "" {
			writes = append(writes, mongo.NewDeleteOneModel().SetFilter(key))
		} else {
			writes = append(writes, mongo.NewUpdateOneModel().SetFilter(key).SetUpsert(true).SetUpdate(bson.M{"$set": bson.M{"folder": c.ID}}))
		}
	}
	_, err := coll.BulkWrite(ctx, writes)
	return err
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
	return nil
}

type folderFilter struct {
	plan      *folderPlan
	direction int64
	target    string
	names     map[string]string
}

func (s *Server) folderFilter(r *http.Request, a Actor, d int64, online bson.M) (*folderFilter, error) {
	q := r.URL.Query()
	if q.Get("folders") != "1" {
		return nil, nil
	}
	dir, _ := online["direction_id"].(int64)
	target := q.Get("folder_id")
	if target != "" && dir == 0 {
		return nil, bad("direction_required")
	}
	if target != "" && target != "none" {
		if _, err := bson.ObjectIDFromHex(target); err != nil {
			return nil, bad("invalid_folder")
		}
	}
	f := &folderFilter{direction: dir, target: target, names: map[string]string{}}
	if dir == 0 && q.Get("q") == "" {
		return f, nil
	}
	plan, err := s.Store.plan(r.Context(), a.OrganizationID, d)
	if err != nil {
		return nil, err
	}
	f.plan = plan
	for _, g := range plan.Folders {
		if dir == 0 || g.Direction == dir {
			f.names[g.ID.Hex()] = g.Title
		}
	}
	return f, nil
}

func (f *folderFilter) lookup() mongo.Pipeline {
	if len(f.names) == 0 {
		return nil
	}
	key := bson.M{"$concat": bson.A{f.plan.ID + ":", bson.M{"$toString": "$direction_id"}, ":", bson.M{"$toString": "$_id"}}}
	return mongo.Pipeline{
		catalogStage("$set", bson.M{"folder_key": key}),
		catalogStage("$lookup", bson.M{"from": "test_folders_v1", "localField": "folder_key", "foreignField": "_id", "as": "filing"}),
		catalogStage("$set", bson.M{"folder_id": bson.M{"$arrayElemAt": bson.A{"$filing.folder", 0}}}),
		catalogStage("$unset", bson.A{"folder_key", "filing"}),
	}
}

// At the root only count directions. Search resolves paths after pagination.
// Inside a direction count matching tests in Mongo, never return ID lists.
func (f *folderFilter) finish(pipeline mongo.Pipeline, facets bson.M, selected mongo.Pipeline) mongo.Pipeline {
	if f != nil {
		group := bson.M{"direction": "$direction_id"}
		if f.direction != 0 {
			pipeline = append(pipeline, f.lookup()...)
			group["folder"] = "$folder_id"
		} else {
			facets["items"] = append(facets["items"].(mongo.Pipeline), f.lookup()...)
		}
		if f.target != "" {
			var id any = f.target
			if f.target == "none" {
				id = nil
			}
			for _, k := range []string{"items", "totals"} {
				facets[k] = append(mongo.Pipeline{catalogStage("$match", bson.M{"folder_id": id})}, facets[k].(mongo.Pipeline)...)
			}
		}
		facets["navigation"] = append(selected, catalogStage("$group", bson.M{"_id": group, "count": bson.M{"$sum": 1}}))
	}
	return append(pipeline, catalogStage("$facet", facets))
}
func (f *folderFilter) name(id string) string {
	if f != nil {
		return f.names[id]
	}
	return ""
}
func (f *folderFilter) view(rows []folderRow, admin bool) *Navigation {
	if f == nil {
		return nil
	}
	nav := &Navigation{Directions: []DirectionCount{}, Folders: []Folder{}}
	totals := map[int64]int{}
	counts := map[string]int{}
	for _, row := range rows {
		totals[row.Key.Direction] += row.Count
		counts[row.Key.Folder] += row.Count
	}
	for id, n := range totals {
		nav.Directions = append(nav.Directions, DirectionCount{id, n})
	}
	slices.SortFunc(nav.Directions, func(a, b DirectionCount) int { return int(a.ID - b.ID) })
	if f.plan != nil {
		nav.Revision = f.plan.Revision
		for _, g := range f.plan.Folders {
			if g.Direction != f.direction {
				continue
			}
			g.Count = counts[g.ID.Hex()]
			if admin || g.Count > 0 {
				nav.Folders = append(nav.Folders, g)
			}
		}
	}
	return nav
}
