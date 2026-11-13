package exams

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestMigrationSQLLargeSharedBank(t *testing.T) {
	db := v2TestDB(t)
	seeded := migrationSeedLegacyTest(t, db, "classic", true)
	f := fixtureDomain(t, "round_down")
	f.e.ID = seeded.e.ID
	f.e.OrganizationID = seeded.e.OrganizationID
	f.e.OwnerDivisionID = 1
	f.e.Name = "Synthetic large migration"
	f.e.DirectionID = 7
	for len(f.e.Questions) < 5000 {
		id := f.e.Alloc()
		f.e.Questions = append(f.e.Questions, Question{ID: id, PartID: f.e.Parts[0].ID, Text: fmt.Sprintf("Synthetic bulk question %d", id), Answer: "Synthetic answer", Revision: 1})
	}
	f.e.Revision++
	f.e.ContentRevision++
	f.start(t)
	f.vote(t, f.x1, .5)
	d := f.e.Divisions[1]
	template := d.Attempts[0]
	assignment := d.Assignments[0]
	for i := 1; i < 500; i++ {
		student := Member{AccountID: int64(10000 + i), FullName: fmt.Sprintf("Synthetic pupil %d", i), Role: "student", Active: true}
		as := assignment
		as.ID = f.e.Alloc()
		as.Student = student
		d.Assignments = append(d.Assignments, as)
		at := template
		at.ID = f.e.Alloc()
		at.AssignmentID = as.ID
		at.Student = student
		at.Presented = append([]Presented(nil), template.Presented...)
		for j := range at.Presented {
			at.Presented[j].ID = f.e.Alloc()
			at.Presented[j].Rounds = append([]Round(nil), template.Presented[j].Rounds...)
			for k := range at.Presented[j].Rounds {
				at.Presented[j].Rounds[k].ID = f.e.Alloc()
			}
		}
		d.Attempts = append(d.Attempts, at)
	}
	raw := migrationFixtureWire(t, f.e, true)
	if _, err := db.Exec("UPDATE exams_catalog_v1 SET document=?,next_id=?,revision=? WHERE organization_id=? AND id=?", raw, f.e.NextID, f.e.Revision, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	m := MigrationManager{DB: db, BatchSize: 100}
	began := time.Now()
	run, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	frozen := time.Now()
	if run.Counts["attempts"] != 500 || run.Counts["questions"] != 5000 {
		t.Fatal("large fixture was not captured")
	}
	run, err = m.Copy(ctx, run.OrganizationID, run.ExamID, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	copied := time.Now()
	run, err = m.Verify(ctx, run.OrganizationID, run.ExamID, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	verified := time.Now()
	run, err = m.Activate(ctx, run.OrganizationID, run.ExamID, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	activated := time.Now()
	var banks, bankQuestions, attempts int
	for _, q := range []struct {
		table  string
		target *int
	}{{"exam_definitions_v2", &banks}, {"exam_definition_questions_v2", &bankQuestions}, {"exam_attempts_v2", &attempts}} {
		if err = db.QueryRow("SELECT COUNT(*) FROM "+q.table+" WHERE organization_id=? AND exam_id=?", run.OrganizationID, run.ExamID).Scan(q.target); err != nil {
			t.Fatal(err)
		}
	}
	if banks != 1 || bankQuestions != 5000 || attempts != 500 {
		t.Fatalf("shared bank multiplied: banks=%d questions=%d attempts=%d", banks, bankQuestions, attempts)
	}
	evidence, _ := json.Marshal(map[string]any{"synthetic": true, "attempts": attempts, "questions": bankQuestions, "banks": banks, "source_bytes": len(raw), "batch_size": run.BatchSize, "checkpoints": run.Checkpoints, "freeze_ms": frozen.Sub(began).Milliseconds(), "copy_ms": copied.Sub(frozen).Milliseconds(), "verify_ms": verified.Sub(copied).Milliseconds(), "activate_ms": activated.Sub(verified).Milliseconds()})
	t.Log(string(evidence))
}

func TestMigrationSQLOutsideManagerFlow(t *testing.T) {
	db := v2TestDB(t)
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%t", compact), func(t *testing.T) {
			f := migrationSeedLegacyTest(t, db, "outside_lms", compact)
			ctx := context.Background()
			m := MigrationManager{DB: db, BatchSize: 10}
			run, err := m.Freeze(ctx, f.e.OrganizationID, f.e.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = m.Copy(ctx, run.OrganizationID, run.ExamID, run.RunID); err != nil {
				t.Fatal(err)
			}
			if _, err = m.Verify(ctx, run.OrganizationID, run.ExamID, run.RunID); err != nil {
				t.Fatal(err)
			}
			if _, err = m.Activate(ctx, run.OrganizationID, run.ExamID, run.RunID); err != nil {
				t.Fatal(err)
			}
			actual, err := load(ctx, db, run.OrganizationID, run.ExamID, false)
			if err != nil {
				t.Fatal(err)
			}
			hash, err := MigrationBusinessHash(actual)
			if err != nil || hash != run.BusinessHash {
				t.Fatal("outside result changed during manager flow")
			}
		})
	}
}
