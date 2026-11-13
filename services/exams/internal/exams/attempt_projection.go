package exams

// The workspace needs the open round and the immediately preceding discussion,
// not an ever-growing voting history. The dedicated rounds endpoint owns history.
func workspaceQuestionDTO(at *Attempt, q *Presented, a Actor, admin bool) map[string]any {
	copy := *q
	if len(copy.Rounds) > 2 {
		copy.Rounds = copy.Rounds[len(copy.Rounds)-2:]
	}
	row := questionDTO(at, &copy, a, admin)
	completed := 0
	if len(q.Rounds) > 0 {
		last := q.Rounds[len(q.Rounds)-1]
		completed = last.Number
		if last.Status == "open" {
			completed--
		}
	}
	row["completed_rounds_count"] = completed
	row["last_completed_round"] = nil
	for i := len(copy.Rounds) - 1; i >= 0; i-- {
		if copy.Rounds[i].Status != "open" {
			row["last_completed_round"] = roundDTO(&copy.Rounds[i], a, len(at.Members), admin, at.Members)
			break
		}
	}
	return row
}

func resultExamSummary(e *Exam, d *Division) map[string]any {
	return map[string]any{"id": e.ID, "name": e.Name, "exam_type": e.Kind, "direction_id": e.DirectionID, "date": d.Date, "exam_date": examDateValue(e, d.ID), "start_at": d.Config.StartAt, "end_at": d.Config.EndAt, "training_enabled": d.TrainingEnabled}
}
