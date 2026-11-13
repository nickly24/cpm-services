package exams

// Fixed SQL identifiers; user input is never interpolated as an identifier.
type v2Table struct{ Keys, Columns []string }

var v2Tables = map[string]v2Table{
	"exam_headers_v2":               {Keys: []string{"organization_id", "exam_id"}, Columns: []string{"owner_division_id", "direction_id", "name", "exam_type"}},
	"exam_placements_v2":            {Keys: []string{"organization_id", "exam_id", "division_id"}, Columns: []string{"definition_key"}},
	"exam_parts_v2":                 {Keys: []string{"organization_id", "exam_id", "id"}, Columns: []string{"position_no"}},
	"exam_questions_v2":             {Keys: []string{"organization_id", "exam_id", "id"}, Columns: []string{"part_id", "position_no"}},
	"exam_definitions_v2":           {Keys: []string{"organization_id", "exam_id", "definition_key"}, Columns: []string{}},
	"exam_definition_parts_v2":      {Keys: []string{"organization_id", "exam_id", "definition_key", "id"}, Columns: []string{"position_no"}},
	"exam_definition_questions_v2":  {Keys: []string{"organization_id", "exam_id", "definition_key", "id"}, Columns: []string{"part_id", "position_no"}},
	"exam_commissions_v2":           {Keys: []string{"organization_id", "exam_id", "division_id", "id"}, Columns: []string{"position_no"}},
	"exam_commission_members_v2":    {Keys: []string{"organization_id", "exam_id", "division_id", "commission_id", "account_id"}, Columns: []string{"position_no"}},
	"exam_assignments_v2":           {Keys: []string{"organization_id", "exam_id", "division_id", "id"}, Columns: []string{"student_account_id", "attempt_no", "history_generation", "position_no"}},
	"exam_assignment_members_v2":    {Keys: []string{"organization_id", "exam_id", "division_id", "assignment_id", "account_id"}, Columns: []string{"position_no"}},
	"exam_privileges_v2":            {Keys: []string{"organization_id", "exam_id", "division_id", "student_account_id"}, Columns: []string{}},
	"exam_attempts_v2":              {Keys: []string{"organization_id", "exam_id", "division_id", "id"}, Columns: []string{"assignment_id", "student_account_id", "history_generation", "status", "state_version", "definition_key", "ov_status", "ov_comment", "ov_revision", "position_no"}},
	"exam_attempt_members_v2":       {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "account_id"}, Columns: []string{"position_no"}},
	"exam_presented_questions_v2":   {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "id"}, Columns: []string{"question_id", "sequence_no", "status"}},
	"exam_rounds_v2":                {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "presented_id", "id"}, Columns: []string{"round_no", "status"}},
	"exam_votes_v2":                 {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "presented_id", "round_id", "account_id"}, Columns: []string{"value_half", "voted_at"}},
	"exam_question_usage_v2":        {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "question_id"}, Columns: []string{}},
	"exam_attempt_part_progress_v2": {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "part_id"}, Columns: []string{}},
	"exam_attempt_results_v2":       {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id"}, Columns: []string{}},
	"exam_appeals_v2":               {Keys: []string{"organization_id", "exam_id", "division_id", "attempt_id", "id"}, Columns: []string{"position_no"}},
	"exam_outside_results_v2":       {Keys: []string{"organization_id", "exam_id", "division_id", "id"}, Columns: []string{"student_account_id", "position_no"}},
}
var v2TableOrder = []string{"exam_headers_v2", "exam_placements_v2", "exam_parts_v2", "exam_questions_v2", "exam_definitions_v2", "exam_definition_parts_v2", "exam_definition_questions_v2", "exam_commissions_v2", "exam_commission_members_v2", "exam_assignments_v2", "exam_assignment_members_v2", "exam_privileges_v2", "exam_attempts_v2", "exam_attempt_members_v2", "exam_presented_questions_v2", "exam_rounds_v2", "exam_votes_v2", "exam_question_usage_v2", "exam_attempt_part_progress_v2", "exam_attempt_results_v2", "exam_appeals_v2", "exam_outside_results_v2"}
