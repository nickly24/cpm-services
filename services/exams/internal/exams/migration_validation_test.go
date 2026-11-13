package exams

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func migrationGoldenFixture(t *testing.T, kind string) *domainFixture {
	t.Helper()
	f := fixtureDomain(t, "round_down")
	f.e.Name = "Synthetic migration fixture"
	f.e.OwnerDivisionID = 1
	f.e.DirectionID = 7
	if kind == "outside_lms" {
		f.e.Kind = kind
		f.e.Parts = nil
		f.e.Questions = nil
		f.e.Divisions[1] = newDivision(1)
		f.e.Divisions[2] = newDivision(2)
		for i, points := range []string{"0", "12345678901234567890.123456789"} {
			f.e.Divisions[1].Outside = append(f.e.Divisions[1].Outside, OutsideResult{ID: f.e.Alloc(), Student: Member{AccountID: int64(11 + i), FullName: "Synthetic outside student"}, Points: json.Number(points), Grade: i, Examinator: "Synthetic examiner", Revision: 1})
		}
		return f
	}
	f.p.StudentID = 11
	f.cmd(t, f.admin, "privilege-put", map[string]any{"expected_revision": 0, "replacement_limit": 1})
	f.start(t)
	q := currentQuestion(f.attempt())
	f.cmd(t, f.x1, "replace-question", map[string]any{"expected_state_version": f.attempt().StateVersion, "presented_question_id": q.ID})
	for i := 0; i < 3; i++ {
		f.vote(t, f.x1, 0)
		f.vote(t, f.x2, 1)
	}
	f.consensus(t, 1)
	f.next(t)
	f.consensus(t, 1)
	f.cmd(t, f.admin, "appeal", map[string]any{"grade": 4, "expected_result_version": f.attempt().ResultVersion})
	r := f.cmd(t, f.admin, "commission-create", map[string]any{"name": "Synthetic retake", "examinator_ids": []int64{21, 23}})
	r = f.cmd(t, f.admin, "retake", map[string]any{"commission_id": r["commission"].(Commission).ID, "expected_history_generation": 1})
	f.p.AssignmentID = r["assignment"].(Assignment).ID
	f.cmd(t, f.x1, "ensure", map[string]any{"expected_history_generation": 1})
	f.p.AttemptID = f.e.Divisions[1].Attempts[1].ID
	f.cmd(t, f.x1, "ready", map[string]any{})
	f.cmd(t, f.x3, "ready", map[string]any{})
	f.cmd(t, f.x1, "start", map[string]any{"expected_state_version": f.attempt().StateVersion})
	f.vote(t, f.x1, .5)
	for student := int64(12); student <= 13; student++ {
		f.p.Members[student] = Member{AccountID: student, FullName: fmt.Sprintf("Synthetic student %d", student), Role: "student", Active: true}
		r = f.cmd(t, f.admin, "assignment-create", map[string]any{"student_account_id": student, "commission_id": f.commission})
		f.p.AssignmentID = r["assignment"].(Assignment).ID
		f.p.StudentID = student
		generation := int64(1)
		if student == 13 {
			for generation < 3 {
				f.cmd(t, f.admin, "history-delete", map[string]any{"expected_history_generation": generation})
				generation++
			}
		}
		f.cmd(t, f.x1, "ensure", map[string]any{"expected_history_generation": generation})
	}
	f.e.Divisions[2].Config = f.e.Divisions[1].Config
	f.p.DivisionID = 2
	f.p.StudentID = 12
	r = f.cmd(t, f.admin, "commission-create", map[string]any{"name": "Another division", "examinator_ids": []int64{21, 22}})
	r = f.cmd(t, f.admin, "assignment-create", map[string]any{"student_account_id": 12, "commission_id": r["commission"].(Commission).ID})
	f.p.AssignmentID = r["assignment"].(Assignment).ID
	f.start(t)
	return f
}

func migrationFixtureWire(t *testing.T, e *Exam, compact bool) []byte {
	t.Helper()
	if compact {
		raw, err := encodeExam(e)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	copy := *e
	copy.Divisions = map[int64]*Division{}
	for id, d := range e.Divisions {
		dd := *d
		dd.Attempts = append([]Attempt(nil), d.Attempts...)
		for i := range dd.Attempts {
			dd.Attempts[i].DefinitionKey = ""
		}
		copy.Divisions[id] = &dd
	}
	raw, err := json.Marshal(&copy)
	if err != nil {
		t.Fatal(err)
	}
	// This is the old wire before OV existed, not new fields serialized as null.
	var object map[string]json.RawMessage
	if err = json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	var divisions map[string]map[string]json.RawMessage
	_ = json.Unmarshal(object["divisions"], &divisions)
	for _, d := range divisions {
		var ats []map[string]json.RawMessage
		_ = json.Unmarshal(d["attempts"], &ats)
		for _, at := range ats {
			delete(at, "ov_status")
			delete(at, "ov_comment")
			delete(at, "ov_revision")
		}
		d["attempts"], _ = json.Marshal(ats)
	}
	object["divisions"], _ = json.Marshal(divisions)
	raw, err = json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func migrationSeedLegacyTest(t *testing.T, db *sql.DB, kind string, compact bool) *domainFixture {
	t.Helper()
	f := migrationGoldenFixture(t, kind)
	f.e.OrganizationID = time.Now().UnixNano()%100000000 + 900000000
	for _, a := range []*Actor{&f.admin, &f.x1, &f.x2, &f.x3, &f.student} {
		a.OrganizationID = f.e.OrganizationID
		a.DivisionID = ptr(1)
		a.DivisionIDs = []int64{1, 2}
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = create(context.Background(), tx, f.e); err != nil {
		t.Fatal(err)
	}
	raw := migrationFixtureWire(t, f.e, compact)
	if _, err = tx.Exec("UPDATE exams_catalog_v1 SET document=? WHERE organization_id=? AND id=?", raw, f.e.OrganizationID, f.e.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tx, er := db.BeginTx(context.Background(), nil)
		if er != nil {
			return
		}
		defer tx.Rollback()
		_ = DeleteV2Snapshot(context.Background(), tx, f.e.OrganizationID, f.e.ID)
		_, _ = tx.Exec("DELETE FROM exams_catalog_v1 WHERE organization_id=? AND id=?", f.e.OrganizationID, f.e.ID)
		_, _ = tx.Exec("DELETE FROM exam_storage_routes_v2 WHERE organization_id=? AND exam_id=?", f.e.OrganizationID, f.e.ID)
		for _, table := range []string{"exams_receipts_v1", "exams_source_v1", "exams_outbox_v1"} {
			_, _ = tx.Exec("DELETE FROM "+table+" WHERE organization_id=?", f.e.OrganizationID)
		}
		_ = tx.Commit()
	})
	return f
}

func TestMigrationGoldenFormatsAndCanonicalState(t *testing.T) {
	for _, kind := range []string{"classic", "outside_lms"} {
		t.Run(kind, func(t *testing.T) {
			f := migrationGoldenFixture(t, kind)
			hashes := []string{}
			for _, compact := range []bool{false, true} {
				wire := migrationFixtureWire(t, f.e, compact)
				e, report, err := ValidateMigrationSource(wire, f.e.NextID, f.e.Revision, f.e.OrganizationID, f.e.ID)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "classic" && (report.Counts["attempts_completed"] != 1 || report.Counts["attempts_in_progress"] != 2 || report.Counts["attempts_pending_ready"] != 2 || report.Counts["appeals"] != 1) {
					t.Fatalf("incomplete golden fixture: %v", report.Counts)
				}
				for _, d := range e.Divisions {
					for _, at := range d.Attempts {
						if at.OVStatus != nil || at.OVComment != nil || at.OVRevision != 0 {
							t.Fatal("legacy OV defaults not null/null/0")
						}
					}
				}
				hashes = append(hashes, report.BusinessHash)
			}
			if hashes[0] != hashes[1] {
				t.Fatal("old and compact wire have different business state")
			}
		})
	}
}

func TestMigrationRejectsCorruptionWithoutRepair(t *testing.T) {
	changes := map[string]func(*Exam){
		"duplicate_question": func(e *Exam) { e.Questions = append(e.Questions, e.Questions[0]) },
		"question_orphan":    func(e *Exam) { e.Questions[0].PartID = 999999 },
		"assignment_orphan":  func(e *Exam) { e.Divisions[1].Attempts[0].AssignmentID = 999999 },
		"student_mismatch":   func(e *Exam) { e.Divisions[1].Attempts[0].Student.AccountID++ },
		"snapshot_changed":   func(e *Exam) { e.Divisions[1].Attempts[0].Presented[0].Question.Text = "unrecorded modification" },
		"foreign_vote":       func(e *Exam) { e.Divisions[1].Attempts[0].Presented[1].Rounds[0].Votes[999] = 1 },
		"duplicate_round":    func(e *Exam) { q := &e.Divisions[1].Attempts[0].Presented[1]; q.Rounds[1].ID = q.Rounds[0].ID },
		"invalid_ov":         func(e *Exam) { v := "unsupported"; e.Divisions[1].Attempts[0].OVStatus = &v },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			f := migrationGoldenFixture(t, "classic")
			change(f.e)
			raw := migrationFixtureWire(t, f.e, true)
			before := append([]byte(nil), raw...)
			if _, _, err := ValidateMigrationSource(raw, f.e.NextID, f.e.Revision, f.e.OrganizationID, f.e.ID); err == nil {
				t.Fatal("corruption accepted")
			}
			if !reflect.DeepEqual(raw, before) {
				t.Fatal("validator edited source")
			}
		})
	}
	f := migrationGoldenFixture(t, "classic")
	raw := migrationFixtureWire(t, f.e, true)
	for _, meta := range [][4]int64{{f.e.NextID, 999, 10, 1}, {f.e.NextID, f.e.Revision, 999, 1}, {1, f.e.Revision, 10, 1}} {
		if _, _, err := ValidateMigrationSource(raw, meta[0], meta[1], meta[2], meta[3]); err == nil {
			t.Fatal("invalid catalog metadata accepted")
		}
	}
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(raw, &doc)
	doc["unexpected_future_field"] = json.RawMessage(`true`)
	broken, _ := json.Marshal(doc)
	if _, _, err := ValidateMigrationSource(broken, f.e.NextID, f.e.Revision, 10, 1); err == nil {
		t.Fatal("unknown source field silently discarded")
	}
	delete(doc, "unexpected_future_field")
	doc["document_version"] = json.RawMessage(`99`)
	broken, _ = json.Marshal(doc)
	if _, _, err := ValidateMigrationSource(broken, f.e.NextID, f.e.Revision, 10, 1); err == nil {
		t.Fatal("unsupported document accepted")
	}
	doc["document_version"] = json.RawMessage(`1`)
	var defs map[string]json.RawMessage
	_ = json.Unmarshal(doc["immutable_definitions"], &defs)
	for key, value := range defs {
		defs[key] = json.RawMessage(strings.Replace(string(value), "Question", "Altered", 1))
		break
	}
	doc["immutable_definitions"], _ = json.Marshal(defs)
	broken, _ = json.Marshal(doc)
	if _, _, err := ValidateMigrationSource(broken, f.e.NextID, f.e.Revision, 10, 1); err == nil {
		t.Fatal("bad immutable checksum accepted")
	}
}

func TestMigrationSQLGoldenRoundTripAndDTOs(t *testing.T) {
	db := v2TestDB(t)
	for _, kind := range []string{"classic", "outside_lms"} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/compact=%t", kind, compact), func(t *testing.T) {
				f := migrationSeedLegacyTest(t, db, kind, compact)
				var raw []byte
				var next, revision int64
				if err := db.QueryRow("SELECT document,next_id,revision FROM exams_catalog_v1 WHERE id=?", f.e.ID).Scan(&raw, &next, &revision); err != nil {
					t.Fatal(err)
				}
				e, report, err := ValidateMigrationSource(raw, next, revision, f.e.OrganizationID, f.e.ID)
				if err != nil {
					t.Fatal(err)
				}
				tx, err := db.BeginTx(context.Background(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err = SetV2Route(context.Background(), tx, e.OrganizationID, e.ID, "LEGACY"); err != nil {
					t.Fatal(err)
				}
				if err = StoreV2Snapshot(context.Background(), tx, e); err != nil {
					t.Fatal(err)
				}
				loaded, err := LoadV2Snapshot(context.Background(), tx, e.OrganizationID, e.ID)
				if err != nil {
					t.Fatal(err)
				}
				hash, err := MigrationBusinessHash(loaded)
				if err != nil || hash != report.BusinessHash {
					t.Fatalf("business state changed: expected=%s actual=%s err=%v", report.BusinessHash, hash, err)
				}
				if kind == "classic" {
					p := Params{DivisionID: 1, StudentID: 11, AttemptID: e.Divisions[1].Attempts[0].ID, Now: f.p.Now, Members: f.p.Members, Query: map[string]string{"limit": "2", "offset": "0"}}
					for _, actor := range []Actor{f.admin, f.x1, f.student} {
						for _, op := range []string{"result", "attempt", "protocol", "results"} {
							before, err1 := Query(e, actor, op, p)
							after, err2 := Query(loaded, actor, op, p)
							a, _ := json.Marshal(before)
							b, _ := json.Marshal(after)
							if fmt.Sprint(err1) != fmt.Sprint(err2) || string(a) != string(b) {
								t.Fatalf("%s role=%s DTO changed (%v / %v)", op, actor.Role, err1, err2)
							}
						}
					}
					// The in-progress retake already contains one half-point vote.
					// Applying the same remaining vote after rehydration must yield
					// the identical next state without reselecting a question.
					active := &e.Divisions[1].Attempts[1]
					question := currentQuestion(active)
					round := question.Rounds[len(question.Rounds)-1]
					p.AttemptID = active.ID
					vote, _ := json.Marshal(map[string]any{"presented_question_id": question.ID, "round_id": round.ID, "value": .5})
					if _, err = Command(e, f.x3, "vote", p, vote); err != nil {
						t.Fatal(err)
					}
					if _, err = Command(loaded, f.x3, "vote", p, vote); err != nil {
						t.Fatal(err)
					}
					h1, _ := MigrationBusinessHash(e)
					h2, _ := MigrationBusinessHash(loaded)
					if h1 != h2 {
						t.Fatal("continued active attempt diverged after migration")
					}
				} else if loaded.Divisions[1].Outside[1].Points.String() != e.Divisions[1].Outside[1].Points.String() {
					t.Fatal("outside points lost precision")
				}
				// Roundtrip is only a shadow copy and may not switch the writer or emit events.
				mode, err := V2StorageMode(context.Background(), tx, e.OrganizationID, e.ID)
				if err != nil || mode != "LEGACY" {
					t.Fatal("shadow copy activated storage")
				}
				var count int
				if err = tx.QueryRow("SELECT COUNT(*) FROM exams_outbox_v1 WHERE organization_id=?", e.OrganizationID).Scan(&count); err != nil || count != 0 {
					t.Fatal("shadow copy emitted result events")
				}
				if err = tx.Commit(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestMigrationCanonicalHashPreservesExactNumbers(t *testing.T) {
	f := migrationGoldenFixture(t, "outside_lms")
	h1, err := MigrationBusinessHash(f.e)
	if err != nil {
		t.Fatal(err)
	}
	f.e.Divisions[1].Outside[1].Points = json.Number("12345678901234567890.123456788")
	h2, err := MigrationBusinessHash(f.e)
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Fatal("canonical hash rounded distinct numbers through float64")
	}
}
