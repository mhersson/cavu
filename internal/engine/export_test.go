package engine

// SetPassHook makes s call f at the end of each pass.
func SetPassHook(s *Scheduler, f func()) { s.passed = f }

// Counted is counted, for the tests of the telling.
var Counted = counted

// CutLine ends a section of a batch's text that was cut for length.
const CutLine = cutLine

// BatchText is the text of b's pull request, as the newest verified task writes it.
func BatchText(b BatchFact) (string, error) {
	body, _, err := b.text()

	return body, err
}
