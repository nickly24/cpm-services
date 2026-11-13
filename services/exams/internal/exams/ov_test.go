package exams

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestOVNullableLifecycleAndIndependentRevision(t *testing.T) {
	f := fixtureDomain(t, "round_down")
	f.start(t)
	if f.attempt().OVStatus != nil || f.attempt().OVComment != nil || f.attempt().OVRevision != 0 {
		t.Fatal("legacy attempt must have empty OV")
	}
	state, result, source := f.attempt().StateVersion, f.attempt().ResultVersion, f.e.Divisions[1].RatingRevision
	apply := func(actor Actor, status, comment any, expected int64) map[string]any {
		return f.cmd(t, actor, "ov", map[string]any{"expected_ov_revision": expected, "ov_status": status, "ov_comment": comment})
	}
	r := apply(f.x1, "remarks", "  Нужно дополнить приложение  ", 0)
	if r["rating_changed"] != false || f.attempt().OVRevision != 1 || *f.attempt().OVComment != "Нужно дополнить приложение" {
		t.Fatal("OV write/normalization")
	}
	if f.attempt().StateVersion != state || f.attempt().ResultVersion != result || f.e.Divisions[1].RatingRevision != source {
		t.Fatal("OV changed exam/scoring versions")
	}
	f.vote(t, f.x2, 1)
	f.fail(t, f.x1, "ov", `{"expected_ov_revision":0,"ov_status":"missing","ov_comment":null}`, "ov_modified")
	r = apply(f.admin, "remarks", "Нужно дополнить приложение", 1)
	if r["changed"] != false || f.attempt().OVRevision != 1 {
		t.Fatal("no-op must not advance version")
	}
	apply(f.x1, "accepted", nil, 1)
	if f.attempt().OVComment != nil || *f.attempt().OVStatus != "accepted" {
		t.Fatal("accepted did not clear comment")
	}
	apply(f.x1, "missing", nil, 2)
	apply(f.x1, nil, nil, 3)
	if f.attempt().OVStatus != nil || f.attempt().OVComment != nil || f.attempt().OVRevision != 4 {
		t.Fatal("explicit null is a valid value")
	}
}
func TestOVValidationPermissionsAndNoMutationOnError(t *testing.T) {
	f := fixtureDomain(t, "round_down")
	f.start(t)
	for _, tc := range []struct{ body, code string }{
		{`{}`, "expected_ov_revision_required"},
		{`{"expected_ov_revision":-1,"ov_status":null,"ov_comment":null}`, "expected_ov_revision_required"},
		{`{"expected_ov_revision":0}`, "ov_fields_required"},
		{`{"expected_ov_revision":0,"ov_status":"unknown","ov_comment":null}`, "invalid_ov_status"},
		{`{"expected_ov_revision":0,"ov_status":2,"ov_comment":null}`, "invalid_ov_status"},
		{`{"expected_ov_revision":0,"ov_status":"accepted","ov_comment":"private"}`, "ov_comment_requires_remarks"},
		{`{"expected_ov_revision":0,"ov_status":null,"ov_comment":"private"}`, "ov_comment_requires_remarks"},
		{`{"expected_ov_revision":0,"ov_status":"remarks","ov_comment":2}`, "invalid_ov_comment"},
	} {
		f.fail(t, f.x1, "ov", tc.body, tc.code)
	}
	long, _ := json.Marshal(map[string]any{"expected_ov_revision": 0, "ov_status": "remarks", "ov_comment": strings.Repeat("я", 2001)})
	f.fail(t, f.x1, "ov", string(long), "invalid_ov_comment")
	payload := `{"expected_ov_revision":0,"ov_status":"remarks","ov_comment":null}`
	f.fail(t, f.x3, "ov", payload, "not_found")
	f.fail(t, f.student, "ov", payload, "not_found")
	readonly := Actor{AccountID: 99, Role: "staff_admin", Permissions: map[string]Permission{"exams": {View: true}}}
	f.fail(t, readonly, "ov", payload, "not_found")
	f.cmd(t, f.x1, "ov", map[string]any{"expected_ov_revision": 0, "ov_status": "remarks", "ov_comment": nil})
	if f.attempt().OVStatus == nil || f.attempt().OVComment != nil {
		t.Fatal("remarks comment must be optional")
	}
}
func TestOVDTOPrivacyAndSnapshotRoundTrip(t *testing.T) {
	f := fixtureDomain(t, "round_down")
	f.e.Name = "Экзамен"
	f.start(t)
	f.cmd(t, f.x1, "ov", map[string]any{"expected_ov_revision": 0, "ov_status": "remarks", "ov_comment": "Комментарий"})
	raw, err := encodeExam(f.e)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeExam(raw, f.e.NextID)
	if err != nil {
		t.Fatal(err)
	}
	at := decoded.Divisions[1].Attempts[0]
	if at.OVRevision != 1 || at.OVStatus == nil || *at.OVStatus != "remarks" || at.OVComment == nil {
		t.Fatal("storage lost OV")
	}
	staff := attemptDTO(f.e, f.e.Divisions[1], f.attempt(), f.x1, f.p)
	if staff["exam_name"] != "Экзамен" || staff["ov_revision"] != int64(1) || !staff["permissions"].(map[string]bool)["can_edit_ov"] {
		t.Fatal("workspace missing staff OV")
	}
	student := resultDTO(f.e, f.e.Divisions[1], f.attempt(), f.student)
	if _, ok := student["ov_status"]; ok {
		t.Fatal("student OV leak")
	}
	if _, ok := student["ov_comment"]; ok {
		t.Fatal("student OV comment leak")
	}
	state, err := Query(f.e, f.x1, "state", f.p)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(state)
	if strings.Contains(string(data), "question_text") || strings.Contains(string(data), "Комментарий") {
		t.Fatal("state digest must not contain content")
	}
}

func TestStateDigestChangesAtWindowAndConfigBoundary(t *testing.T) {
	f := fixtureDomain(t, "round_down")
	f.cmd(t, f.x1, "ensure", map[string]any{"expected_history_generation": 1})
	at := &f.e.Divisions[1].Attempts[0]
	d := f.e.Divisions[1]
	before := f.p
	before.Now = d.Config.StartAt.Add(-time.Second)
	token := attemptStateDTO(f.e, d, at, f.x1, before)["workspace_revision"]
	inside := f.p
	inside.Now = *d.Config.StartAt
	if attemptStateDTO(f.e, d, at, f.x1, inside)["workspace_revision"] == token {
		t.Fatal("start window transition invisible to polling")
	}
	token = attemptStateDTO(f.e, d, at, f.x1, inside)["workspace_revision"]
	if attemptDTO(f.e, d, at, f.x1, inside)["workspace_revision"] != token {
		t.Fatal("workspace and digest tokens diverge")
	}
	later := inside
	later.Now = inside.Now.Add(time.Second)
	if attemptStateDTO(f.e, d, at, f.x1, later)["workspace_revision"] != token {
		t.Fatal("clock alone refreshes workspace on every poll")
	}
	after := f.p
	after.Now = d.Config.EndAt.Add(time.Second)
	if attemptStateDTO(f.e, d, at, f.x1, after)["workspace_revision"] == token {
		t.Fatal("end window transition invisible to polling")
	}
	d.Config.Revision++
	if attemptStateDTO(f.e, d, at, f.x1, inside)["workspace_revision"] == token {
		t.Fatal("configuration update invisible to polling")
	}
}
