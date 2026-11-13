package exams

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Generate a real 1146 error without altering any installed schema/table.
type v2MissingRouteTables struct {
	*sql.DB
	headersMissing bool
}

func (q v2MissingRouteTables) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if strings.Contains(query, "exam_storage_routes_v2") || q.headersMissing && strings.Contains(query, "exam_headers_v2") {
		return q.DB.QueryRowContext(ctx, "SELECT 1 FROM synthetic_exams_table_intentionally_absent_5e370815")
	}
	return q.DB.QueryRowContext(ctx, query, args...)
}
func v2AssertRouteMissing(t *testing.T, err error) {
	t.Helper()
	var api *APIError
	if !errors.As(err, &api) || api.Status != 503 || api.Code != "storage_route_missing" {
		t.Fatalf("want missing route503, got %v", err)
	}
}

func TestV2SQLMissingRouteFailsClosed(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	ctx := context.Background()
	if _, err := db.Exec("DELETE FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	_, err := V2StorageMode(ctx, db, f.e.OrganizationID, f.e.ID)
	v2AssertRouteMissing(t, err)
	_, err = V2ReadStorage(ctx, db, f.e.OrganizationID, f.e.ID)
	v2AssertRouteMissing(t, err)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v2Gate(ctx, tx, f.e.OrganizationID, f.e.ID, true)
	v2AssertRouteMissing(t, err)
	tx.Rollback()
	_, err = load(ctx, db, f.e.OrganizationID, f.e.ID, false)
	v2AssertRouteMissing(t, err)
	s := &Server{DB: db, Deps: &performanceIdentity{actor: f.admin, members: f.p.Members}}
	for _, path := range []string{fmt.Sprintf("/v1/exams/%d", f.e.ID), fmt.Sprintf("/v1/exams/%d/config", f.e.ID), "/v1/exams"} {
		out, code := v2Request(t, s, "GET", path, nil, "")
		if code != 503 || out["error"] != "storage_route_missing" {
			t.Fatalf("archive exposed through %s: %v", path, out)
		}
	}
	out, code := v2Request(t, s, "PUT", fmt.Sprintf("/v1/exams/%d/config", f.e.ID), map[string]any{"expected_revision": f.e.Divisions[1].Config.Revision}, "")
	if code != 503 || out["error"] != "storage_route_missing" {
		t.Fatal("missing route admitted writer", out)
	}
	s.Deps = cutoverIdentity{boundaryIdentity{actor: f.student}}
	for _, path := range []string{"/v1/exams/student-results", "/v1/exams/training/catalog?direction_id=7"} {
		out, code = v2Request(t, s, "GET", path, nil, "")
		if code != 503 || out["error"] != "storage_route_missing" {
			t.Fatalf("archive exposed through %s: %v", path, out)
		}
	}
	if _, err = v2SchemaAvailable(ctx, db, f.e.OrganizationID+1); err != nil {
		t.Fatal("orphan in unrelated organization blocked caller", err)
	}
	if mode, err := V2ReadStorage(ctx, db, f.e.OrganizationID, f.e.ID+1); err != nil || mode != "LEGACY" {
		t.Fatal("unmigrated scope blocked", mode, err)
	}
	t.Log("deleted route rejects detail/config/catalog/student-results/training reads and writes; unrelated scope remains available")
}
func TestV2SQLMissingRouteTableAndPreDDLFallback(t *testing.T) {
	db := v2TestDB(t)
	f := v2SeedTest(t, db)
	ctx := context.Background()
	q := v2MissingRouteTables{DB: db}
	_, err := V2StorageMode(ctx, q, f.e.OrganizationID, f.e.ID)
	v2AssertRouteMissing(t, err)
	_, err = V2ReadStorage(ctx, q, f.e.OrganizationID, f.e.ID)
	v2AssertRouteMissing(t, err)
	_, err = v2SchemaAvailable(ctx, q, f.e.OrganizationID)
	v2AssertRouteMissing(t, err)
	for _, headersMissing := range []bool{false, true} {
		q.headersMissing = headersMissing
		org, id := f.e.OrganizationID, f.e.ID
		if !headersMissing {
			id++
		}
		if mode, err := V2StorageMode(ctx, q, org, id); err != nil || mode != "LEGACY" {
			t.Fatal("pre-DDL legacy mode denied", mode, err)
		}
		if mode, err := V2ReadStorage(ctx, q, org, id); err != nil || mode != "LEGACY" {
			t.Fatal("pre-DDL legacy read denied", mode, err)
		}
	}
	q.headersMissing = true
	if available, err := v2SchemaAvailable(ctx, q, f.e.OrganizationID); err != nil || available {
		t.Fatal("pre-DDL catalog unavailable", available, err)
	}
}
