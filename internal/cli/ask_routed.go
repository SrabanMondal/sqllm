package cli

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode"

	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
)

// routedStrategy is the budget-routed context (PLAN.md "New default
// pipeline" step 1): the whole schema when it fits the context budget,
// otherwise the most relevant tables, each in full, until the budget is
// used. One call, no tools.
type routedStrategy struct{}

func (routedStrategy) Name() AskPipelineMode { return AskModeRouted }

func (routedStrategy) Generate(input AskPipelineInput, generationModel string, log *slog.Logger) (Generation, error) {
	rc, err := buildRoutedContext(input, log)
	if err != nil {
		return Generation{}, err
	}
	input.emit(AskContextEvent{Whole: rc.All, Tables: rc.Tables, Tokens: rc.Tokens})
	prompt := input.Query + "\n\n" + rc.Text

	iterTrace := AskIterationTrace{Iteration: 1, FullTables: len(rc.Tables), PromptChars: len(prompt)}
	resp, err := input.plainClient().GenerateWithRetry(generationModel, prompt)
	if err != nil {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("routed SQL generation failed: %w", err)
	}
	finalSQL := cleanSQL(resp.Content)
	if finalSQL == "" {
		appendAskIterationTrace(input.Trace, iterTrace)
		return Generation{}, fmt.Errorf("LLM returned empty response in routed mode")
	}
	iterTrace.ProducedSQL = true
	appendAskIterationTrace(input.Trace, iterTrace)
	return Generation{SQL: finalSQL, Iterations: 1, RetrievedTables: rc.Tables, ContextTokens: rc.Tokens}, nil
}

// routedContext is the schema part of a routed prompt.
type routedContext struct {
	Text   string   // rendered schema context (header, optional note, tables)
	Tables []string // tables sent, lower-cased and sorted
	Tokens int      // estimateTokens(Text)
	All    bool     // true when every table was sent
}

// buildRoutedContext renders the whole schema and sends it when its estimate
// fits the budget. Otherwise it ranks tables (semantic + lexical hybrid),
// pulls in foreign-key neighbours, and adds tables in full, in rank order,
// while they fit. It never sends a partial table.
func buildRoutedContext(input AskPipelineInput, log *slog.Logger) (routedContext, error) {
	if log == nil {
		log = slog.Default()
	}
	tables, err := input.Store.GetTables()
	if err != nil {
		return routedContext{}, fmt.Errorf("failed to load schema for routed mode: %w", err)
	}
	if len(tables) == 0 {
		return routedContext{}, fmt.Errorf("routed mode: the metadata store has no tables (run scan first)")
	}
	budget := input.ContextBudget
	if budget <= 0 {
		budget = DefaultContextBudget
	}

	opt := tableRenderOptions{Profiles: input.RenderProfiles, Privacy: input.Privacy, DBType: input.DBType}
	intentOf := intentsFromTables(tables)
	rendered := make([]string, len(tables))
	for i, t := range tables {
		rendered[i] = renderTableContext(t, intentOf, opt) + "\n"
	}

	const allHeader = "Database schema (all tables):\n"
	full := allHeader + strings.Join(rendered, "")
	if tok := estimateTokens(full); tok <= budget {
		log.Info("routed context: whole schema fits", "tables", len(tables), "tokens", tok, "budget", budget)
		return routedContext{Text: full, Tables: lowerSortedNames(tables, nil), Tokens: tok, All: true}, nil
	}

	order := rankTablesForQuestion(input, tables, log)
	order = withForeignKeyNeighbours(order, tables)

	const header = "Database schema (selected tables):\n"
	// The note's final count is not known yet; reserve room for the widest
	// form (N = M) so the finished text stays within the estimate.
	noteFor := func(n int) string {
		return fmt.Sprintf("Showing %d of %d tables most relevant to the question.\n\n", n, len(tables))
	}
	used := estimateTokens(header + noteFor(len(tables)))

	var picked []int
	for _, i := range order {
		cost := estimateTokens(rendered[i])
		if used+cost > budget && len(picked) > 0 {
			continue // a smaller, lower-ranked table may still fit
		}
		// The first table is always sent, even when it alone passes the
		// budget: a prompt with no schema cannot be answered.
		picked = append(picked, i)
		used += cost
	}

	if len(picked) == len(tables) {
		// Can only happen when the per-table estimates round below the
		// whole-text estimate; send the whole schema as such.
		tok := estimateTokens(full)
		return routedContext{Text: full, Tables: lowerSortedNames(tables, nil), Tokens: tok, All: true}, nil
	}

	var b strings.Builder
	b.WriteString(header)
	b.WriteString(noteFor(len(picked)))
	for _, i := range picked {
		b.WriteString(rendered[i])
	}
	text := b.String()
	tok := estimateTokens(text)

	names := make([]string, 0, len(picked))
	for _, i := range picked {
		names = append(names, tables[i].TableName)
	}
	log.Info("routed context: selected tables", "tables", names, "of", len(tables), "tokens", tok, "budget", budget)
	return routedContext{Text: text, Tables: lowerSortedNames(tables, picked), Tokens: tok}, nil
}

// lowerSortedNames returns the lower-cased, sorted names of tables[idx] (all
// tables when idx is nil).
func lowerSortedNames(tables []db.TableSchema, idx []int) []string {
	var names []string
	if idx == nil {
		for _, t := range tables {
			names = append(names, strings.ToLower(strings.TrimSpace(t.TableName)))
		}
	} else {
		for _, i := range idx {
			names = append(names, strings.ToLower(strings.TrimSpace(tables[i].TableName)))
		}
	}
	sort.Strings(names)
	return names
}

// rrfK is the reciprocal-rank-fusion constant (the usual 60): a table's
// fused score is the sum of 1/(rrfK+rank) over the rankings it appears in.
const rrfK = 60

// rankTablesForQuestion orders every table (indexes into tables) by a hybrid
// of two rankings fused with reciprocal rank fusion:
//   - semantic: the store's embedding search over all tables (no threshold);
//   - lexical: question words matched against table names (3 points),
//     column names (2) and intent, label and column hints (1).
//
// When the embedding call fails the lexical ranking is used alone. Tables in
// neither ranking keep their schema order at the end.
func rankTablesForQuestion(input AskPipelineInput, tables []db.TableSchema, log *slog.Logger) []int {
	index := make(map[string]int, len(tables))
	for i, t := range tables {
		index[strings.ToLower(t.TableName)] = i
	}
	score := make([]float64, len(tables))

	embedModel := ""
	if input.Runtime != nil {
		embedModel = input.Runtime.Models.Embedding
	}
	if input.AskClient != nil {
		sem, err := input.Store.FindRelevantTablesWithThreshold(input.Query, len(tables), -1, llm.WithContext(input.ctx(), input.AskClient), embedModel)
		if err != nil {
			log.Warn("routed context: semantic ranking failed, using lexical ranking only", "error", err)
		}
		for rank, t := range sem {
			if i, ok := index[strings.ToLower(t.TableName)]; ok {
				score[i] += 1.0 / float64(rrfK+rank+1)
			}
		}
	}

	lex := lexicalScores(input.Query, tables)
	lexOrder := make([]int, 0, len(tables))
	for i, s := range lex {
		if s > 0 {
			lexOrder = append(lexOrder, i)
		}
	}
	sort.SliceStable(lexOrder, func(a, b int) bool { return lex[lexOrder[a]] > lex[lexOrder[b]] })
	for rank, i := range lexOrder {
		score[i] += 1.0 / float64(rrfK+rank+1)
	}

	order := make([]int, len(tables))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return score[order[a]] > score[order[b]] })
	return order
}

// withForeignKeyNeighbours inserts each table's foreign-key neighbours right
// after it in the ranking: every table it references, and the two best
// ranked tables that reference it (capped so a hub table referenced by
// dozens of tables does not crowd out the rest). Each table appears once.
func withForeignKeyNeighbours(order []int, tables []db.TableSchema) []int {
	index := make(map[string]int, len(tables))
	for i, t := range tables {
		index[strings.ToLower(t.TableName)] = i
	}
	rankOf := make([]int, len(tables))
	for r, i := range order {
		rankOf[i] = r
	}

	in := make([][]int, len(tables))
	outEdges := make([][]int, len(tables))
	for i, t := range tables {
		seen := map[int]bool{i: true}
		add := func(name string) {
			j, ok := index[strings.ToLower(strings.TrimSpace(name))]
			if !ok || seen[j] {
				return
			}
			seen[j] = true
			outEdges[i] = append(outEdges[i], j)
			in[j] = append(in[j], i)
		}
		for _, fk := range t.ForeignKeys {
			add(fk.ToTable)
		}
		for _, c := range t.Columns {
			if c.IsForeignKey {
				add(c.RefTable)
			}
		}
	}

	const maxIncoming = 2
	byRank := func(s []int) []int {
		c := append([]int(nil), s...)
		sort.SliceStable(c, func(a, b int) bool { return rankOf[c[a]] < rankOf[c[b]] })
		return c
	}

	placed := make([]bool, len(tables))
	result := make([]int, 0, len(tables))
	place := func(i int) {
		if !placed[i] {
			placed[i] = true
			result = append(result, i)
		}
	}
	for _, i := range order {
		if placed[i] {
			continue
		}
		place(i)
		for _, j := range byRank(outEdges[i]) {
			place(j)
		}
		incoming := byRank(in[i])
		if len(incoming) > maxIncoming {
			incoming = incoming[:maxIncoming]
		}
		for _, j := range incoming {
			place(j)
		}
	}
	return result
}

// lexicalScores scores each table by question words found in its name (3),
// its column names (2), or its intent, label and column hints (1). Each
// question word counts once per table, at its best level.
func lexicalScores(question string, tables []db.TableSchema) []float64 {
	terms := questionTerms(question)
	scores := make([]float64, len(tables))
	if len(terms) == 0 {
		return scores
	}
	for i, t := range tables {
		nameTok := tokenSet(t.TableName)
		colTok := map[string]bool{}
		textTok := tokenSet(t.Intent + " " + t.Label)
		for _, c := range t.Columns {
			for k := range tokenSet(c.Name) {
				colTok[k] = true
			}
			for k := range tokenSet(c.SemanticHint) {
				textTok[k] = true
			}
		}
		for term := range terms {
			switch {
			case nameTok[term]:
				scores[i] += 3
			case colTok[term]:
				scores[i] += 2
			case textTok[term]:
				scores[i] += 1
			}
		}
	}
	return scores
}

var questionStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "what": true, "which": true, "who": true,
	"whom": true, "whose": true, "how": true, "many": true, "much": true, "are": true, "was": true,
	"were": true, "has": true, "have": true, "had": true, "does": true, "did": true, "from": true,
	"that": true, "this": true, "these": true, "those": true, "there": true, "their": true,
	"they": true, "them": true, "its": true, "not": true, "all": true, "any": true, "each": true,
	"than": true, "more": true, "most": true, "least": true, "less": true, "list": true,
	"give": true, "show": true, "find": true, "please": true, "among": true, "between": true,
	"into": true, "per": true, "when": true, "where": true, "will": true, "can": true, "also": true,
	"refer": true, "refers": true, "mean": true, "means": true, "calculate": true, "state": true,
	"indicate": true, "provide": true, "only": true, "other": true, "about": true,
}

// questionTerms returns the question's distinct content words, stemmed.
func questionTerms(q string) map[string]bool {
	terms := map[string]bool{}
	for _, w := range splitWords(q) {
		if len(w) < 3 || questionStopwords[w] {
			continue
		}
		terms[stem(w)] = true
	}
	return terms
}

// tokenSet splits identifiers and text into stemmed lower-case words:
// snake_case, camelCase, spaces and punctuation all separate words.
func tokenSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range splitWords(s) {
		if len(w) < 2 {
			continue
		}
		set[stem(w)] = true
	}
	return set
}

func splitWords(s string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range s {
		switch {
		case unicode.IsLetter(r):
			// camelCase boundary: lower followed by upper
			if unicode.IsUpper(r) && unicode.IsLower(prev) {
				flush()
			}
			if unicode.IsDigit(prev) {
				flush()
			}
			cur = append(cur, r)
		case unicode.IsDigit(r):
			if unicode.IsLetter(prev) {
				flush()
			}
			cur = append(cur, r)
		default:
			flush()
		}
		prev = r
	}
	flush()
	return words
}

// stem is a deliberately tiny plural stripper so "clients" meets "client"
// and "categories" meets "category".
func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 4 && strings.HasSuffix(w, "sses"):
		return w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us"):
		return w[:len(w)-1]
	}
	return w
}
