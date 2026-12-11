package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"patchman-be/internal/mcpscope"
)

// TestMeasureToolSurface logs what the tool list costs an agent's context
// (bytes and a rough token count, bytes/4) and holds it to a budget. Run with
// -v to see the numbers.
func TestMeasureToolSurface(t *testing.T) {
	cs := connect(t, echoEngine())
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Tools)
	annotated := 0
	for _, tl := range res.Tools {
		if tl.Annotations != nil {
			annotated++
		}
	}
	t.Logf("tools=%d annotated=%d tools/list=%d bytes (~%d tokens)", len(res.Tools), annotated, len(b), len(b)/4)
	instr := len(serverInstructions(mcpscope.Parse(nil)))
	t.Logf("instructions=%d bytes (~%d tokens)", instr, instr/4)

	lcs, init := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	lres, err := lcs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lb, _ := json.Marshal(lres.Tools)
	li := len(init.Instructions)
	find := text(t, call(t, lcs, findToolsName, map[string]any{"q": "kafka lag"}))
	// Worst cases: broad queries whose hits carry big schemas and the rules.
	worst5, worst10 := 0, 0
	for _, q := range []string{"request", "git pipeline", "qa review", "test case"} {
		worst5 = max(worst5, len(text(t, call(t, lcs, findToolsName, map[string]any{"q": q}))))
		worst10 = max(worst10, len(text(t, call(t, lcs, findToolsName, map[string]any{"q": q, "limit": 10}))))
	}
	t.Logf("find_tools worst reply: default limit=%d bytes, limit 10=%d bytes", worst5, worst10)
	t.Logf("lean: tools=%d tools/list=%d bytes + instructions=%d bytes (~%d tokens); find_tools(kafka lag) reply=%d bytes (~%d tokens)",
		len(lres.Tools), len(lb), li, (len(lb)+li)/4, len(find), len(find)/4)

	// Budgets: raise one only on purpose — every byte here is paid by every
	// agent session (full list: clients without deferred tool loading).
	const (
		maxFullList    = 116_000
		maxInstr       = 6_000
		maxLeanFirst   = 16_000 // lean tools/list + lean instructions
		maxFindToolsRe = 10_000 // default limit (5)
		maxFindTools10 = 14_000 // limit 10
	)
	if len(b) > maxFullList {
		t.Errorf("tools/list is %d bytes, budget %d: shorten descriptions/schemas or raise the budget on purpose", len(b), maxFullList)
	}
	if instr > maxInstr {
		t.Errorf("instructions are %d bytes, budget %d", instr, maxInstr)
	}
	if len(lb)+li > maxLeanFirst {
		t.Errorf("lean first load is %d bytes, budget %d", len(lb)+li, maxLeanFirst)
	}
	if worst5 > maxFindToolsRe || worst10 > maxFindTools10 {
		t.Errorf("find_tools worst replies %d / %d bytes, budgets %d / %d", worst5, worst10, maxFindToolsRe, maxFindTools10)
	}
}

// Every built-in tool must be classified in annotations.go.
func TestEveryToolAnnotated(t *testing.T) {
	cs := connect(t, echoEngine())
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tl := range res.Tools {
		seen[tl.Name] = true
		if tl.Annotations == nil {
			t.Errorf("tool %s has no annotations — classify it in annotations.go", tl.Name)
		}
	}
	for name := range toolKinds {
		if !seen[name] {
			t.Errorf("annotations.go lists %s but no such tool is registered", name)
		}
	}
	// Spot checks (absent hints mean the MCP defaults).
	for _, tl := range res.Tools {
		switch tl.Name {
		case "git_repos":
			if !tl.Annotations.ReadOnlyHint {
				t.Error("git_repos must be read-only")
			}
		case "delete_note", "git_play_job", "run_db_query":
			// MCP default: a write without destructiveHint is destructive.
			if tl.Annotations.ReadOnlyHint || (tl.Annotations.DestructiveHint != nil && !*tl.Annotations.DestructiveHint) {
				t.Errorf("%s must be destructive", tl.Name)
			}
		case "remember":
			if tl.Annotations.ReadOnlyHint || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
				t.Error("remember is an additive write")
			}
		}
	}
}

// Only non-default hints go on the wire; the meaning stays the same.
func TestHintsOmitDefaults(t *testing.T) {
	for k, want := range map[toolKind]string{
		readLocal:   `{"openWorldHint":false,"readOnlyHint":true}`,
		readRemote:  `{"readOnlyHint":true}`,
		createLocal: `{"destructiveHint":false,"openWorldHint":false}`,
		deleteLocal: `{"idempotentHint":true,"openWorldHint":false}`,
		writeRemote: `{}`,
		addRemote:   `{"destructiveHint":false}`,
	} {
		b, _ := json.Marshal(hintsFor(k))
		if string(b) != want {
			t.Errorf("kind %b: %s, want %s", k, b, want)
		}
	}
}
