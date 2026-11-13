package exams

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf8"
)

// OV belongs to one attempt. Its independent version never invalidates votes,
// question transitions, result appeals or rating-source revisions.
func canEditOV(a Actor, at *Attempt) bool {
	return a.Can(true) || examiner(a, at.Members)
}
func authorizeOV(e *Exam, a Actor, p Params) error {
	d, err := e.Division(p.DivisionID)
	if err != nil {
		return err
	}
	i := attemptIndex(d, p.AttemptID)
	if i < 0 {
		return Missing
	}
	if !canEditOV(a, &d.Attempts[i]) {
		return Missing
	}
	return nil
}
func ovCommand(e *Exam, d *Division, a Actor, p Params, input json.RawMessage) (any, error) {
	if err := authorizeOV(e, a, p); err != nil {
		return nil, err
	}
	var in struct {
		Expected *int64          `json:"expected_ov_revision"`
		Status   json.RawMessage `json:"ov_status"`
		Comment  json.RawMessage `json:"ov_comment"`
	}
	if err := strict(input, &in); err != nil {
		return nil, err
	}
	if in.Expected == nil || *in.Expected < 0 {
		return nil, Bad("expected_ov_revision_required")
	}
	if len(in.Status) == 0 || len(in.Comment) == 0 {
		return nil, Bad("ov_fields_required")
	}
	var status, comment *string
	if !bytes.Equal(bytes.TrimSpace(in.Status), []byte("null")) {
		var value string
		if json.Unmarshal(in.Status, &value) != nil || !oneOf(value, "accepted", "remarks", "missing") {
			return nil, Bad("invalid_ov_status")
		}
		status = &value
	}
	if !bytes.Equal(bytes.TrimSpace(in.Comment), []byte("null")) {
		var value string
		if json.Unmarshal(in.Comment, &value) != nil || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 2000 || len(value) > 8000 {
			return nil, Bad("invalid_ov_comment")
		}
		value = strings.TrimSpace(value)
		if value != "" {
			comment = &value
		}
	}
	if comment != nil && (status == nil || *status != "remarks") {
		return nil, Bad("ov_comment_requires_remarks")
	}
	at := &d.Attempts[attemptIndex(d, p.AttemptID)]
	if at.OVRevision != *in.Expected {
		return nil, Conflict("ov_modified")
	}
	changed := !reflect.DeepEqual(at.OVStatus, status) || !reflect.DeepEqual(at.OVComment, comment)
	if changed {
		at.OVStatus = status
		at.OVComment = comment
		at.OVRevision++
	}
	outcome := "ov_unchanged"
	if changed {
		outcome = "ov_updated"
	}
	result := lifecycleResponse(e, d, at, a, p, changed, outcome, map[string]any{"applied_ov_revision": at.OVRevision})
	return result, nil
}
func appendOVDTO(row map[string]any, at *Attempt, a Actor) {
	if a.Role == "student" {
		return
	}
	row["ov_status"] = at.OVStatus
	row["ov_comment"] = at.OVComment
	row["ov_revision"] = at.OVRevision
}
func attemptStateDTO(e *Exam, d *Division, at *Attempt, a Actor, p Params) map[string]any {
	row := map[string]any{"id": at.ID, "exam_id": e.ID, "exam_name": e.Name, "state_version": at.StateVersion, "result_version": at.ResultVersion, "ov_revision": at.OVRevision, "status": at.Status, "phase": at.Phase, "server_now": p.Now}
	row["workspace_revision"] = workspaceRevision(e, d, at, a, p)
	row["current_presented_id"] = nil
	row["current_round_id"] = nil
	if q := currentQuestion(at); q != nil {
		row["current_presented_id"] = q.ID
		if len(q.Rounds) > 0 {
			row["current_round_id"] = q.Rounds[len(q.Rounds)-1].ID
		}
	}
	row["permissions"] = map[string]bool{"can_edit_ov": canEditOV(a, at)}
	return row
}

// Readiness can change without an attempt mutation: configuration edits and
// crossing the scheduled window must refresh an already-open workspace.
func workspaceRevision(e *Exam, d *Division, at *Attempt, a Actor, p Params) string {
	beforeStart := d.Config.StartAt != nil && p.Now.Before(*d.Config.StartAt)
	afterEnd := d.Config.EndAt != nil && p.Now.After(*d.Config.EndAt)
	return fmt.Sprintf("%d/%d/%d/%t/%t/%t", e.Revision, d.Revision, d.Config.Revision, beforeStart, afterEnd, canEditOV(a, at))
}
