package tests

import (
	"context"
	"encoding/json"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFolderPermissionsAndScope(t *testing.T) {
	a := adminCatalogActor()
	a.Permissions["tests"] = Permission{View: true}
	s := &Server{}
	for _, role := range []string{"student", "staff_admin"} {
		a.Role = role
		if _, _, err := s.changeFolder(nil, a, 11); err != denied {
			t.Fatal(role)
		}
	}
	p := folderPlan{}
	if err := p.apply(FolderCommand{Action: "create", Title: "Тема", Direction: 13}); err != nil {
		t.Fatal(err)
	}
	if p.apply(FolderCommand{Action: "create", Title: " тема ", Direction: 13}) == nil {
		t.Fatal("duplicate")
	}
	if p.apply(FolderCommand{Action: "delete", ID: p.Folders[0].ID.Hex(), Direction: 14}) == nil {
		t.Fatal("wrong direction")
	}
}
func TestFoldersIntegration(t *testing.T) {
	uri := os.Getenv("CPM_FOLDERS_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("dedicated localhost MongoDB required")
	}
	if uri != "mongodb://127.0.0.1:27321/?replicaSet=qa" {
		t.Fatal("wrong database")
	}
	ctx := context.Background()
	client, e := mongo.Connect(options.Client().ApplyURI(uri))
	if e != nil {
		t.Fatal(e)
	}
	defer client.Disconnect(ctx)
	db := client.Database("folders_qa_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	core := adminCatalogCore(t, 7, &atomic.Int64{})
	defer core.Close()
	s := &Server{Store: &Store{Collection: db.Collection(CollectionName)}, Dependencies: NewDependencies(Config{CoreURL: core.URL})}
	a := adminCatalogActor()
	student := a
	student.Role = "student"
	docs := []Document{cacheDocument(), cacheDocument(), cacheDocument(), cacheDocument()}
	start, end := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 10, 20, 59, 59, 0, time.UTC)
	for i := range docs {
		docs[i].Placements = []Placement{{DivisionID: 11, Settings: Settings{Published: i != 2, StartAt: &start, EndAt: &end}}, {DivisionID: 12, Settings: Settings{Published: true}}}
		if i == 3 {
			docs[i].DirectionID = 14
		}
		if _, e := s.Store.Collection.InsertOne(ctx, docs[i]); e != nil {
			t.Fatal(e)
		}
	}
	ext := ExternalTestDocument{ID: bson.NewObjectID(), OrganizationID: 7, DivisionID: 11, DirectionID: 13, Name: "Внешний", Date: "2026-12-11", Revision: 1}
	if _, e := s.Store.External().InsertOne(ctx, ext); e != nil {
		t.Fatal(e)
	}
	change := func(c FolderCommand, ok bool) {
		t.Helper()
		c.Direction = 13
		body, _ := json.Marshal(c)
		r := httptest.NewRequest("PUT", "/", strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		_, code, e := s.changeFolder(r, a, 11)
		if ok != (e == nil && code == 200) {
			t.Fatalf("%+v %v %d", c, e, code)
		}
	}
	read := func(params string) StudentCatalogView {
		t.Helper()
		v, _, e := s.studentCatalog(httptest.NewRequest("GET", "/?include_external=true"+params, nil), student, 11)
		if e != nil {
			t.Fatal(e)
		}
		return v.(StudentCatalogView)
	}
	old := read("")
	if root := read("&folders=1&limit=1"); len(root.Navigation.Directions) != 2 || len(root.Items) != 1 {
		t.Fatal(root)
	}
	if old.Navigation != nil || old.Total != 4 {
		t.Fatal(old)
	}
	change(FolderCommand{Action: "create", Title: "Первая", Tests: []bson.ObjectID{docs[3].ID}}, false)
	change(FolderCommand{Action: "create", Title: "Первая", Tests: []bson.ObjectID{docs[0].ID, ext.ID}}, true)
	change(FolderCommand{Action: "create", Title: "Скрытая", Revision: 1, Tests: []bson.ObjectID{docs[2].ID}}, true)
	change(FolderCommand{Action: "create", Title: "Старый запрос", Revision: 1}, false)
	nav := read("&folders=1&direction_id=13&limit=1").Navigation
	if len(nav.Folders) != 1 || nav.Folders[0].Count != 2 || len(nav.Directions) != 1 {
		t.Fatal(nav)
	}
	id := nav.Folders[0].ID.Hex()
	base := "&folders=1&direction_id=13&folder_id="
	inside := read(base + id + "&date_to=2026-12-10")
	if inside.Total != 1 || inside.Items[0].ID != docs[0].ID || inside.Items[0].FolderName != "Первая" || inside.Navigation.Folders[0].Count != 1 {
		t.Fatal(inside)
	}
	if read(base+"none").Total != 1 || read(base+id+"&status=external").Total != 1 || read("&folders=1&q=Внеш").Total != 1 {
		t.Fatal("folder selection")
	}
	admin, _, e := s.adminCatalog(httptest.NewRequest("GET", "/?direction_id=13&folders=1&include_external=true&folder_id=none&limit=1", nil), a, 11, false)
	if e != nil || admin.(AdminCatalogView).Total != 1 || len(admin.(AdminCatalogView).Navigation.Folders) != 2 {
		t.Fatal(admin, e)
	}
	if other, e := s.Store.plan(ctx, 7, 12); e != nil || len(other.Folders) > 0 {
		t.Fatal(other, e)
	}
	if other, e := s.Store.plan(ctx, 8, 11); e != nil || len(other.Folders) > 0 {
		t.Fatal(other, e)
	}
	raw, _ := json.Marshal(read(""))
	if strings.Contains(string(raw), "folder") || strings.Contains(string(raw), "navigation") || read("").Total != old.Total {
		t.Fatal("old client changed")
	}
	change(FolderCommand{Revision: 2, Action: "move", ID: id, Tests: []bson.ObjectID{docs[1].ID}}, true)
	change(FolderCommand{Revision: 3, Action: "edit", ID: id, Title: "Новое имя"}, true)
	if read(base+id).Total != 3 {
		t.Fatal("move")
	}
	change(FolderCommand{Revision: 4, Action: "delete", ID: id}, true)
	if read(base+"none").Total != 3 || len(read("&folders=1&direction_id=13").Navigation.Folders) != 0 {
		t.Fatal("delete")
	}
	if doc, e := s.Store.Get(ctx, 7, docs[0].ID); e != nil || doc.Revision != 1 {
		t.Fatal("changed test")
	}
}
