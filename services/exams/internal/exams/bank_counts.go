package exams

// Lightweight relational queries carry grouped counts instead of question IDs
// or texts. A full domain aggregate leaves BankCounts nil and remains unchanged.
func examBankCounts(e *Exam) map[int64]int {
	if e.BankCounts != nil {
		return e.BankCounts
	}
	out := map[int64]int{}
	for _, q := range e.Questions {
		out[q.PartID]++
	}
	return out
}
func examQuestionCount(e *Exam) int {
	if e.BankCounts == nil {
		return len(e.Questions)
	}
	n := 0
	for _, count := range e.BankCounts {
		n += count
	}
	return n
}
func examHasQuestions(e *Exam) bool { return examQuestionCount(e) > 0 }
