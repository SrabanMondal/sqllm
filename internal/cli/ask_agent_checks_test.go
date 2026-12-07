package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/SrabanMondal/text2sql/internal/db"
)

const emptySQL = "SELECT id FROM orders WHERE status = 'shipped'"

func TestResultChecksFire(t *testing.T) {
	cases := []struct {
		sql, check, text string
	}{
		{emptySQL, checkEmpty, "The result has 0 rows."},
		{"SELECT status, COUNT(*) FROM orders GROUP BY status", checkNullGroup, "Column status is NULL or blank in 1 of 3 rows"},
		{"SELECT city, COUNT(*) FROM (SELECT CASE WHEN city = 'Lyon' THEN '  ' ELSE city END AS city FROM customers) GROUP BY city", checkNullGroup, "Column city is NULL or blank"},
		{"SELECT id, NULL AS x FROM orders", checkAllNullColumn, "Column x is NULL or blank in every row"},
		{"SELECT city, '' AS note FROM customers", checkAllNullColumn, "Column note is NULL or blank in every row"},
		{"SELECT email FROM customers WHERE id = 3", checkSingleNull, "single NULL or blank value"},
	}
	for _, c := range cases {
		e := agentEnvFor(t, db.PrivacySamples)
		out := e.submitSQL(c.sql)
		if out.IsError || out.FinalSQL != "" || !strings.Contains(out.Content, c.text) ||
			!strings.Contains(out.Content, "submit_sql with the same query unchanged") || !strings.HasSuffix(out.Summary, ": asked to re-check") {
			t.Errorf("%s: outcome = %+v", c.sql, out)
		}
		if got := e.checks.fired; len(got) != 1 || got[0] != c.check {
			t.Errorf("%s: fired = %v, want %s", c.sql, got, c.check)
		}
	}

	// Clean results pass at once, and numeric NULLs are no label group.
	for _, q := range []string{
		"SELECT status, COUNT(*) FROM orders WHERE status IS NOT NULL GROUP BY status",
		"SELECT COUNT(*) FROM orders",
		"SELECT id, CASE WHEN id = 1 THEN NULL ELSE amount END FROM orders",
		// a plain list (no GROUP BY) may keep NULL labels
		"SELECT id, status FROM orders",
	} {
		e := agentEnvFor(t, db.PrivacySamples)
		if out := e.submitSQL(q); out.FinalSQL != q || len(e.checks.fired) != 0 {
			t.Errorf("%s: outcome = %+v, fired %v", q, out, e.checks.fired)
		}
	}
	if out := agentEnvFor(t, db.PrivacySamples).submitSQL(emptySQL); toolResultSummary(out) != "0 rows: asked to re-check" {
		t.Errorf("summary = %q", toolResultSummary(out))
	}
}

func TestResultCheckPrivacyWording(t *testing.T) {
	q := "SELECT status, COUNT(*) FROM orders GROUP BY status"
	for _, p := range []string{db.PrivacySamples, db.PrivacySamplesUnmasked, db.PrivacyShape, db.PrivacySchema} {
		out := agentEnvFor(t, p).submitSQL(q)
		if strings.Contains(out.Content, "Shipped") || strings.Contains(out.Content, "pending") {
			t.Errorf("%s: feedback shows values: %q", p, out.Content)
		}
		counts := strings.Contains(out.Content, "1 of 3 rows")
		if p == db.PrivacySchema {
			if counts || !strings.Contains(out.Content, "in some rows") {
				t.Errorf("schema: feedback = %q", out.Content)
			}
		} else if !counts {
			t.Errorf("%s: feedback = %q", p, out.Content)
		}
	}
}

func TestNormalizeSQLForCompare(t *testing.T) {
	a := normalizeSQLForCompare("SELECT  id\nFROM Orders WHERE status = 'Shipped' ;")
	b := normalizeSQLForCompare("select id from orders where STATUS = 'Shipped'")
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if normalizeSQLForCompare("SELECT 'A  b'") == normalizeSQLForCompare("SELECT 'a b'") {
		t.Fatal("literals must keep their case and spaces")
	}
	if got := normalizeSQLForCompare("SELECT 'it''s'  FROM t"); got != "select 'it''s' from t" {
		t.Fatalf("quoted quote: %q", got)
	}
}

func TestAgentFixAfterCheckFeedback(t *testing.T) {
	fixed := "SELECT id FROM orders WHERE status = 'Shipped'"
	chat := newScriptedChat(submit("s1", emptySQL), submit("s2", fixed))
	in := agentInput(t, chat, "")
	var events []AskToolEvent
	in.OnEvent = func(e AskEvent) {
		if te, ok := e.(AskToolEvent); ok {
			events = append(events, te)
		}
	}
	gen, err := agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != fixed || gen.Iterations != 2 {
		t.Fatalf("gen = %+v, %v", gen, err)
	}
	if !reflect.DeepEqual(gen.ResultChecks, []string{checkEmpty, checkChanged}) {
		t.Errorf("checks = %v", gen.ResultChecks)
	}
	res := lastMessage(chat.reqs[1]).Content
	if len(res) != 1 || res[0].IsError || res[0].ToolUseID != "s1" || !strings.Contains(res[0].Content, "0 rows") {
		t.Errorf("feedback = %+v", res)
	}
	checkAppendOnly(t, chat.reqs)
	if len(events) != 2 || events[0].Summary != "0 rows: asked to re-check" || events[0].IsError || events[1].Summary != "accepted" {
		t.Errorf("events = %+v", events)
	}
}

func TestAgentSameSQLAfterFeedbackIsAccepted(t *testing.T) {
	again := "select id from ORDERS  where status = 'shipped';"
	chat := newScriptedChat(submit("s1", emptySQL), submit("s2", again))
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || len(chat.reqs) != 2 || normalizeSQLForCompare(gen.SQL) != normalizeSQLForCompare(emptySQL) {
		t.Fatalf("gen = %+v, %v, %d calls", gen, err, len(chat.reqs))
	}
	if !reflect.DeepEqual(gen.ResultChecks, []string{checkEmpty, checkUnchanged}) {
		t.Errorf("checks = %v", gen.ResultChecks)
	}
}

func TestAgentCheckRoundCap(t *testing.T) {
	third := "SELECT id FROM orders WHERE status = 'SHIPPED'"
	chat := newScriptedChat(
		submit("s1", emptySQL),
		submit("s2", "SELECT id FROM orders WHERE status = 'Pending'"),
		submit("s3", third),
	)
	gen, err := agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || gen.SQL != third || len(chat.reqs) != 3 {
		t.Fatalf("gen = %+v, %v, %d calls", gen, err, len(chat.reqs))
	}
	if !reflect.DeepEqual(gen.ResultChecks, []string{checkEmpty, checkEmpty, checkChanged}) {
		t.Errorf("checks = %v", gen.ResultChecks)
	}
}

// Once the nudge is due, and in finish, a submission is accepted unchecked.
func TestAgentChecksSkippedNearBudgetAndInFinish(t *testing.T) {
	chat := newScriptedChat(
		runQ("q1", "SELECT 1"), runQ("q2", "SELECT 2"), runQ("q3", "SELECT 3"), runQ("q4", "SELECT 4"),
		submit("q5", emptySQL),
	)
	in := agentInput(t, chat, "")
	in.Agent = AgentBudget{MaxTurns: 5}
	gen, err := agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != emptySQL || gen.ResultChecks != nil {
		t.Fatalf("nudge: gen = %+v, %v", gen, err)
	}

	// Turn budget used: the final call's submission is taken as it is.
	chat = newScriptedChat(runQ("a", "SELECT 1"), runQ("b", "SELECT 2"), submit("c", emptySQL))
	in = agentInput(t, chat, "")
	in.Agent = AgentBudget{MaxTurns: 2}
	gen, err = agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != emptySQL || len(chat.reqs) != 3 {
		t.Fatalf("finish: gen = %+v, %v", gen, err)
	}

	// Feedback, then the model stops without submitting: finish accepts.
	chat = newScriptedChat(submit("s1", emptySQL), sayText("I am not sure."), submit("f", emptySQL))
	gen, err = agentStrategy{}.Generate(agentInput(t, chat, ""), "m", quietLog())
	if err != nil || gen.SQL != emptySQL || len(chat.reqs) != 3 {
		t.Fatalf("finish after feedback: gen = %+v, %v, %d calls", gen, err, len(chat.reqs))
	}
}

func TestAgentResultChecksOff(t *testing.T) {
	chat := newScriptedChat(submit("s1", emptySQL))
	in := agentInput(t, chat, "")
	in.Agent = AgentBudget{NoResultChecks: true}
	gen, err := agentStrategy{}.Generate(in, "m", quietLog())
	if err != nil || gen.SQL != emptySQL || len(chat.reqs) != 1 || gen.ResultChecks != nil {
		t.Fatalf("gen = %+v, %v, %d calls", gen, err, len(chat.reqs))
	}
	var desc string
	for _, d := range chat.reqs[0].Tools {
		if d.Function.Name == toolSubmitSQL {
			desc = d.Function.Description
		}
	}
	if strings.Contains(desc, "re-check") {
		t.Errorf("submit_sql description with checks off = %q", desc)
	}
}

func TestVariantResultChecksOff(t *testing.T) {
	base := defaultBirdOpts()
	off := base
	off.Agent.NoResultChecks = true
	if v := off.variant(AskModeAgent); v != "checks=off" {
		t.Fatalf("variant = %q", v)
	}
	if off.caseKey(AskModeRouted, 7, "m") != base.caseKey(AskModeRouted, 7, "m") {
		t.Fatal("result checks should not change the routed key")
	}
	if base.variant(AskModeAgent) != "" {
		t.Fatal("default checks should keep the old agent key")
	}
}
