package cli

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// batchSidecar records a submitted batch next to the results file, so an
// interrupted run picks the finished batch up again instead of paying twice.
type batchSidecar struct {
	BatchID  string `json:"batch_id"`
	Model    string `json:"model"`
	Evidence bool   `json:"evidence"`
	IDs      []int  `json:"question_ids"`
}

func batchSidecarPath(outPath string) string { return outPath + ".batch.json" }

func sameIDs(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]int(nil), a...)
	y := append([]int(nil), b...)
	sort.Ints(x)
	sort.Ints(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func batchCustomID(qid int) string { return "q" + strconv.Itoa(qid) }

// estimateBatchCost guesses a batch's price before it is sent: about 3.5
// characters per input token, plus an allowance for output and thinking.
func estimateBatchCost(model string, prompts []string, outputPerItem int64) float64 {
	total := 0.0
	for _, p := range prompts {
		// priced per request: the long-context tier depends on each prompt's size
		total += llm.EstimateCost(model, int64(len(p))/3+1, outputPerItem, true)
	}
	return total
}

// runFullSchemaBatch sends every pending full_schema prompt as one Message
// Batch and returns the results keyed by question id.
func runFullSchemaBatch(
	gen llm.BatchGenerator,
	model string,
	outPath string,
	evidence bool,
	prompts map[int]string,
	guard budgetGuard,
	log *slog.Logger,
) (map[int]llm.BatchResult, error) {
	ids := make([]int, 0, len(prompts))
	for id := range prompts {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	sidecar := batchSidecarPath(outPath)
	var batchID string
	if data, err := os.ReadFile(sidecar); err == nil {
		var s batchSidecar
		if json.Unmarshal(data, &s) == nil && s.Model == model && s.Evidence == evidence && sameIDs(s.IDs, ids) {
			batchID = s.BatchID
			fmt.Printf("Reusing submitted batch %s for %d full_schema questions\n", batchID, len(ids))
		}
	}

	if batchID == "" {
		texts := make([]string, 0, len(ids))
		items := make([]llm.BatchItem, 0, len(ids))
		for _, id := range ids {
			texts = append(texts, prompts[id])
			items = append(items, llm.BatchItem{ID: batchCustomID(id), Prompt: prompts[id]})
		}
		est := estimateBatchCost(model, texts, 2000)
		if !guard.allow(est) {
			return nil, fmt.Errorf("budget: batch of %d would cost about $%.3f, but $%.3f of $%.2f is already spent", len(ids), est, guard.spent(), guard.budget)
		}
		id, err := gen.SubmitBatch(model, items)
		if err != nil {
			return nil, err
		}
		batchID = id
		b, _ := json.MarshalIndent(batchSidecar{BatchID: id, Model: model, Evidence: evidence, IDs: ids}, "", "  ")
		if err := os.WriteFile(sidecar, b, 0644); err != nil {
			log.Warn("could not save batch sidecar", "error", err)
		}
		fmt.Printf("Submitted batch %s with %d full_schema questions (estimated $%.3f); waiting for it to finish...\n", id, len(ids), est)
	}

	raw, err := gen.WaitBatch(batchID, 20*time.Second, 24*time.Hour)
	if err != nil {
		return nil, err
	}
	out := make(map[int]llm.BatchResult, len(ids))
	for _, id := range ids {
		r, ok := raw[batchCustomID(id)]
		if !ok {
			r = llm.BatchResult{Err: fmt.Errorf("LLM API request failed: no batch result for %s", batchCustomID(id))}
		}
		out[id] = r
	}
	return out, nil
}
