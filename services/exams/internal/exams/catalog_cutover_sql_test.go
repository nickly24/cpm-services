package exams

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Execute a real cutover immediately after MySQL finishes the legacy half of
// each HTTP catalog, before its V2 query starts. No timing/sleep is involved.
type cutoverConnector struct {
	driver.Connector
	afterLegacy func() error
}

func (c cutoverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return cutoverConn{Conn: conn, afterLegacy: c.afterLegacy}, nil
}

type cutoverConn struct {
	driver.Conn
	afterLegacy func() error
}

func (c cutoverConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, options)
}
func (c cutoverConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if strings.Contains(query, "FROM exams_catalog_v1 WHERE organization_id=?") && strings.Contains(query, "NOT EXISTS") {
		return &cutoverRows{Rows: rows, afterLegacy: c.afterLegacy}, nil
	}
	return rows, nil
}

type cutoverRows struct {
	driver.Rows
	afterLegacy func() error
	once        sync.Once
	err         error
}

func (r *cutoverRows) Close() error {
	r.once.Do(func() {
		r.err = r.Rows.Close()
		if r.err == nil {
			r.err = r.afterLegacy()
		}
	})
	return r.err
}

type cutoverIdentity struct{ boundaryIdentity }

func (cutoverIdentity) Fetch(*http.Request, int64, []int64, int64, []int64, []string) (ReferenceSet, error) {
	var refs ReferenceSet
	err := json.Unmarshal([]byte(`{"directions":[{"id":7,"name":"Synthetic direction","is_active":true}],"divisions":[{"id":1,"is_active":true}]}`), &refs)
	return refs, err
}

func seedCutoverCatalog(t *testing.T, db *sql.DB) *domainFixture {
	t.Helper()
	f := fixtureDomain(t, "round_down")
	f.start(t)
	f.consensus(t, 1)
	f.next(t)
	f.consensus(t, 1)
	f.e.OrganizationID = time.Now().UnixNano()%100000000 + 900000000
	f.e.Name, f.e.OwnerDivisionID, f.e.DirectionID = "Synthetic catalog cutover", 1, 7
	f.e.Divisions[1].TrainingEnabled = true
	for _, actor := range []*Actor{&f.admin, &f.student} {
		actor.OrganizationID, actor.DivisionID, actor.DivisionIDs = f.e.OrganizationID, ptr(1), []int64{1}
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = create(ctx, tx, f.e); err == nil {
		err = StoreV2Snapshot(ctx, tx, f.e)
	}
	if err == nil {
		err = SetV2Route(ctx, tx, f.e.OrganizationID, f.e.ID, "VERIFIED")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tx, er := db.BeginTx(ctx, nil)
		if er != nil {
			t.Error(er)
			return
		}
		defer tx.Rollback()
		if er = DeleteV2Snapshot(ctx, tx, f.e.OrganizationID, f.e.ID); er == nil {
			_, er = tx.ExecContext(ctx, "DELETE FROM exams_catalog_v1 WHERE organization_id=? AND id=?", f.e.OrganizationID, f.e.ID)
		}
		if er == nil {
			_, er = tx.ExecContext(ctx, "DELETE FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID)
		}
		if er == nil {
			er = tx.Commit()
		}
		if er != nil {
			t.Error(er)
		}
	})
	return f
}

func TestCatalogSQLCutoverKeepsSingleStorageSnapshot(t *testing.T) {
	db := v2TestDB(t)
	for _, route := range []string{"/v1/exams", "/v1/exams/student-results", "/v1/exams/training/catalog?direction_id=7"} {
		t.Run(route, func(t *testing.T) {
			f := seedCutoverCatalog(t, db)
			raw, err := os.ReadFile(os.Getenv("CPM_EXAMS_V2_DSN_FILE"))
			if err != nil {
				t.Fatal("read isolated DSN")
			}
			cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal("parse isolated DSN")
			}
			cfg.ParseTime, cfg.Loc = true, time.UTC
			// Keep parameterized reads on QueryContext so the driver wrapper can
			// observe their Rows.Close instead of MySQL's prepared-statement path.
			cfg.InterpolateParams = true
			connector, err := mysql.NewConnector(cfg)
			if err != nil {
				t.Fatal("create isolated connector")
			}
			cutovers := 0
			intercepted := sql.OpenDB(cutoverConnector{connector, func() error {
				cutovers++
				tx, err := db.BeginTx(context.Background(), nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if err = SetV2Route(context.Background(), tx, f.e.OrganizationID, f.e.ID, "V2"); err != nil {
					return err
				}
				return tx.Commit()
			}})
			defer intercepted.Close()
			actor := f.student
			if route == "/v1/exams" {
				actor = f.admin
			}
			server := &Server{DB: intercepted, Deps: cutoverIdentity{boundaryIdentity{actor: actor}}}
			read := func() {
				t.Helper()
				w := httptest.NewRecorder()
				server.Handler().ServeHTTP(w, httptest.NewRequest("GET", route, nil))
				if w.Code != 200 {
					t.Fatalf("status %d: %s", w.Code, w.Body)
				}
				var response struct {
					Data json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				var rows []map[string]any
				if strings.Contains(route, "training/catalog") {
					err = json.Unmarshal(response.Data, &rows)
				} else {
					var page struct {
						Items []map[string]any `json:"items"`
						Total int              `json:"total"`
					}
					err = json.Unmarshal(response.Data, &page)
					rows = page.Items
					if page.Total != 1 {
						t.Errorf("cutover inflated catalog total: %d", page.Total)
					}
				}
				if err != nil || len(rows) != 1 {
					t.Fatalf("cutover duplicated or lost exam: rows=%d err=%v body=%s", len(rows), err, w.Body)
				}
				item := rows[0]
				id := item["id"]
				if exam, ok := item["exam"].(map[string]any); ok {
					id = exam["id"]
				} else if examID, ok := item["exam_id"]; ok {
					id = examID
				}
				if fmt.Sprint(id) != fmt.Sprint(f.e.ID) {
					t.Fatalf("wrong exam: %v", id)
				}
			}
			read()
			if cutovers != 1 {
				t.Fatalf("cutover must occur between storage reads, got %d", cutovers)
			}
			// A new HTTP request sees the V2 owner and still returns exactly one exam.
			read()
		})
	}
}
