package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/SrabanMondal/text2sql/internal/bench"
)

// birdQID is a BIRD question's integer question_id (bench.BIRD writes it as
// the question ID in decimal). Results files store it as a JSON number.
func birdQID(q bench.Question) int {
	n, _ := strconv.Atoi(q.ID)
	return n
}

// checkBirdIDs makes sure every question has an integer ID, so birdQID is exact.
func checkBirdIDs(qs []bench.Question) error {
	for _, q := range qs {
		if _, err := strconv.Atoi(q.ID); err != nil {
			return fmt.Errorf("question %q (%s): bird-eval needs integer question ids", q.ID, q.DBID)
		}
	}
	return nil
}

// birdPrompt is the question the model sees, with BIRD's evidence appended
// as a hint when evidence is on (the usual BIRD setting).
func birdPrompt(q bench.Question, withEvidence bool) string {
	text := strings.TrimSpace(q.Text)
	if withEvidence && strings.TrimSpace(q.Evidence) != "" {
		text += "\nEvidence (business definitions you must follow): " + strings.TrimSpace(q.Evidence)
	}
	return text
}
