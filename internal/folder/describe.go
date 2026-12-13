package folder

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/llm"
)

// DescribeSystemPrompt is the system prompt of the LLM pass.
const DescribeSystemPrompt = "You document database schemas for people and AI agents who write SQL. " +
	"Reply with one JSON object only, no prose and no code fence."

// singlesPerRequest is how many single-table areas share one LLM request.
const singlesPerRequest = 25

// Request is one LLM request of the compile pass: in fk area mode one
// multi-table area, or a group of single-table areas; in llm area mode a
// pack of tables that need purposes (Kind KindPurposes) or the table list of
// one database to group into areas (Kind KindGrouping).
type Request struct {
	ID       string   // letters, digits and '-'; also the batch custom id
	Kind     string   // "" (fk mode), KindPurposes or KindGrouping
	AreaSlug string   // multi-table area to name; "" for a group of single tables
	Areas    []string // slugs of the areas this request covers
	Tables   []TableBrief
	Entries  []GroupEntry // KindGrouping: the tables and families to group
	Prompt   string
}

// Request kinds of the llm area mode.
const (
	KindPurposes = "purposes"
	KindGrouping = "grouping"
)

// TableBrief is what the LLM sees of one table.
type TableBrief struct {
	Name        string
	Description string // stored description ("" when none)
	NeedPurpose bool
	Columns     []ColumnBrief
	// llm area mode: columns left out by the cap, and the family this table
	// stands for ("" when none) with its size.
	MoreColumns int
	Family      string
	FamilySize  int
}

// GroupEntry is one line of a grouping request: a table, or a family by its
// pattern.
type GroupEntry struct {
	Name    string   // table name or family pattern
	Members []string // the tables it stands for
	Info    string   // purpose, or the first column names
}

// ColumnBrief is one column of a TableBrief.
type ColumnBrief struct {
	Name, Type, Description string
	Codes                   []string // code values, when the privacy mode shows them
}

// Response is what the LLM pass returns for one Request.
type Response struct {
	AreaName string                       `json:"area_name"`
	Summary  string                       `json:"summary"`
	Purposes map[string]string            `json:"purposes"`
	Glossary map[string]map[string]string `json:"glossary"`
	Areas    []ResponseArea               `json:"areas,omitempty"` // KindGrouping
}

// ResponseArea is one area of a grouping reply.
type ResponseArea struct {
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Tables  []string `json:"tables"`
}

// Describer runs the LLM pass. Results are keyed by Request.ID; a request
// missing from the result is simply not applied (it is asked again next time).
type Describer interface {
	Describe(ctx context.Context, reqs []Request) (map[string]Response, error)
}

// Estimate is the size and price of an LLM pass.
type Estimate struct {
	Requests     int
	InputTokens  int64
	OutputTokens int64
	CostUSD      float64
	Model        string
	Batch        bool
	PriceKnown   bool
}

// expectedOutput guesses a request's output tokens.
func expectedOutput(r Request) int64 {
	if r.Kind == KindGrouping {
		// each entry's name once, plus area names and summaries
		return 300 + 12*int64(len(r.Entries))
	}
	n := int64(20)
	if r.AreaSlug != "" {
		n += 50
	}
	for _, t := range r.Tables {
		n += 40 // glossary allowance
		if t.NeedPurpose {
			n += 35
		}
	}
	return n
}

func estimate(reqs []Request, model string, batch bool) Estimate {
	e := Estimate{Requests: len(reqs), Model: model, Batch: batch, PriceKnown: llm.PriceKnown(model)}
	sys := int64(EstimateTokens(DescribeSystemPrompt))
	for _, r := range reqs {
		in := int64(EstimateTokens(r.Prompt)) + sys
		out := expectedOutput(r)
		e.InputTokens += in
		e.OutputTokens += out
		e.CostUSD += llm.EstimateCost(model, in, out, batch) // priced per request
	}
	return e
}

// plus adds another pass's estimate to this one.
func (e Estimate) plus(o Estimate) Estimate {
	e.Requests += o.Requests
	e.InputTokens += o.InputTokens
	e.OutputTokens += o.OutputTokens
	e.CostUSD += o.CostUSD
	return e
}

// buildPrompt writes the prompt of one request.
func buildPrompt(r Request) string {
	var b strings.Builder
	if r.AreaSlug != "" {
		b.WriteString("These tables form one area of a database: they are linked by foreign keys.\n")
	} else {
		b.WriteString("These tables are unrelated single tables of one database.\n")
	}
	b.WriteString("Return JSON in this shape:\n")
	if r.AreaSlug != "" {
		b.WriteString(`{"area_name": "...", "summary": "...", "purposes": {"<table>": "..."}, "glossary": {"<table>": {"<term>": "<meaning>"}}}` + "\n")
		b.WriteString("- area_name: 2 to 4 plain words naming what the area is about. summary: one sentence, under 20 words.\n")
	} else {
		b.WriteString(`{"purposes": {"<table>": "..."}, "glossary": {"<table>": {"<term>": "<meaning>"}}}` + "\n")
	}
	b.WriteString("- purposes: one sentence (under 20 words) for each table marked NEEDS PURPOSE, and no others.\n")
	b.WriteString("- glossary: meanings of abbreviations in table or column names and of the listed code values, at most 8 per table, " +
		"only when you are confident; leave out what you would guess. Use the exact code value or abbreviation as the term.\n\nTables:\n")
	for _, t := range r.Tables {
		b.WriteString("\n### " + t.Name)
		if t.NeedPurpose {
			b.WriteString(" (NEEDS PURPOSE)")
		}
		b.WriteString("\n")
		if t.Description != "" {
			b.WriteString("Description: " + clipRunes(t.Description, 300) + "\n")
		}
		for _, c := range t.Columns {
			line := "- " + c.Name + " " + c.Type
			if c.Description != "" {
				line += ": " + clipRunes(oneLine(c.Description), 100)
			}
			if len(c.Codes) > 0 {
				line += " [codes: " + strings.Join(c.Codes, ", ") + "]"
			}
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

// parseResponse reads a model reply, tolerating text around the JSON object.
func parseResponse(text string) (Response, error) {
	var r Response
	i, j := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if i < 0 || j < i {
		return r, fmt.Errorf("no JSON object in reply")
	}
	if err := json.Unmarshal([]byte(text[i:j+1]), &r); err != nil {
		return r, err
	}
	return r, nil
}

// LLMDescriber is the Describer backed by a chat model. With Batch set, all
// requests go as one asynchronous batch (half price); otherwise one call each.
// The chat model's system prompt should be DescribeSystemPrompt.
type LLMDescriber struct {
	Chat  llm.ChatModel
	Batch llm.BatchGenerator // nil: one call per request
	Model string
	Log   *slog.Logger
}

// Describe sends the requests and parses the replies. A request that fails
// or returns bad JSON is logged and left out.
func (d *LLMDescriber) Describe(ctx context.Context, reqs []Request) (map[string]Response, error) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	out := map[string]Response{}
	if len(reqs) == 0 {
		return out, nil
	}
	if d.Batch != nil {
		items := make([]llm.BatchItem, len(reqs))
		for i, r := range reqs {
			items[i] = llm.BatchItem{ID: r.ID, Prompt: r.Prompt}
		}
		id, err := d.Batch.SubmitBatch(d.Model, items)
		if err != nil {
			return nil, err
		}
		fmt.Printf("Submitted batch %s with %d requests; waiting for it to finish...\n", id, len(items))
		res, err := d.Batch.WaitBatch(id, 20*time.Second, 24*time.Hour)
		if err != nil {
			return nil, err
		}
		for _, r := range reqs {
			br, ok := res[r.ID]
			if !ok || br.Err != nil || br.Response == nil {
				log.Warn("LLM pass: request failed", "id", r.ID, "error", br.Err)
				continue
			}
			parsed, err := parseResponse(br.Response.Content)
			if err != nil {
				log.Warn("LLM pass: bad reply", "id", r.ID, "error", err)
				continue
			}
			out[r.ID] = parsed
		}
		return out, nil
	}
	for _, r := range reqs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		resp, err := d.Chat.GenerateWithRetry(d.Model, r.Prompt)
		if err != nil {
			log.Warn("LLM pass: request failed", "id", r.ID, "error", err)
			continue
		}
		parsed, err := parseResponse(resp.Content)
		if err != nil {
			log.Warn("LLM pass: bad reply", "id", r.ID, "error", err)
			continue
		}
		out[r.ID] = parsed
	}
	return out, nil
}

// pendingRequests lists the LLM requests the current state still needs:
// areas whose tables changed since the LLM pass last covered them.
func (c *compiler) pendingRequests() []Request {
	var reqs []Request
	var singles []*area
	for _, a := range c.m.Areas {
		if st := c.state.Areas[a.Slug]; st.LLMDone && st.Hash == a.Hash {
			continue
		}
		if a.single() {
			if c.needsLLM(a.Tables[0]) {
				singles = append(singles, a)
			}
			continue
		}
		r := Request{ID: "area-" + strconv.Itoa(len(reqs)+1), AreaSlug: a.Slug, Areas: []string{a.Slug}}
		for _, t := range a.Tables {
			r.Tables = append(r.Tables, c.brief(t))
		}
		reqs = append(reqs, r)
	}
	for i := 0; i < len(singles); i += singlesPerRequest {
		end := min(i+singlesPerRequest, len(singles))
		r := Request{ID: "singles-" + strconv.Itoa(i/singlesPerRequest+1)}
		for _, a := range singles[i:end] {
			r.Areas = append(r.Areas, a.Slug)
			r.Tables = append(r.Tables, c.brief(a.Tables[0]))
		}
		reqs = append(reqs, r)
	}
	for i := range reqs {
		reqs[i].Prompt = buildPrompt(reqs[i])
	}
	return reqs
}

// needsLLM reports whether a single table has anything for the LLM pass:
// no stored description, or code-like columns.
func (c *compiler) needsLLM(name string) bool {
	t := c.m.Tables[name].T
	if storedDescription(t) == "" {
		return true
	}
	for _, col := range t.Columns {
		if _, _, ok := codeValues(col); ok {
			return true
		}
	}
	return false
}

func (c *compiler) brief(name string) TableBrief {
	t := c.m.Tables[name].T
	tb := TableBrief{Name: name, Description: storedDescription(t)}
	tb.NeedPurpose = tb.Description == ""
	for _, col := range t.Columns {
		cb := ColumnBrief{Name: col.Name, Type: col.Type, Description: col.SemanticHint}
		if vals, _, ok := codeValues(col); ok {
			cb.Codes = vals
		}
		tb.Columns = append(tb.Columns, cb)
	}
	return tb
}

// applyResponses merges LLM replies into the state. Only requested items are
// taken: purposes for tables that needed one, names for multi-table areas.
func (c *compiler) applyResponses(reqs []Request, res map[string]Response) int {
	written := 0
	for _, r := range reqs {
		resp, ok := res[r.ID]
		if !ok {
			continue
		}
		for _, slug := range r.Areas {
			st := c.state.Areas[slug]
			st.LLMDone = true
			if slug == r.AreaSlug {
				st.Name = clipRunes(oneLine(resp.AreaName), 60)
				st.Summary = clipRunes(oneLine(resp.Summary), 200)
				if st.Name != "" {
					written++
				}
			}
			c.state.Areas[slug] = st
		}
		for _, tb := range r.Tables {
			st := c.state.Tables[tb.Name]
			st.Purpose = ""
			if tb.NeedPurpose {
				st.Purpose = clipRunes(oneLine(resp.Purposes[tb.Name]), maxPurposeRunes)
				if st.Purpose != "" {
					written++
				}
			}
			st.Glossary = nil
			if g := resp.Glossary[tb.Name]; len(g) > 0 {
				keys := make([]string, 0, len(g))
				for k := range g {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				st.Glossary = map[string]string{}
				for _, k := range keys {
					if len(st.Glossary) == 8 {
						break
					}
					term, meaning := clipRunes(oneLine(k), 40), clipRunes(oneLine(g[k]), 160)
					if term != "" && meaning != "" {
						st.Glossary[term] = meaning
					}
				}
				written += len(st.Glossary)
				if len(st.Glossary) == 0 {
					st.Glossary = nil
				}
			}
			c.state.Tables[tb.Name] = st
		}
	}
	return written
}
