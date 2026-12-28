package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInstructionDiffHunks(t *testing.T) {
	before := "outside\na\nb\nfirst\nc\nd\ne\nsecond\nf\ng\nomit\nh\ni\nj\nlast\nk\nl\noutside\n"
	after := strings.NewReplacer("first", "one\nextra", "second", "two", "last", "three").Replace(before)
	if got := instructionDiff(before, after, false); got != "Instructions changed (+4/-3)" {
		t.Fatal(got)
	}
	const want = `Instructions changed (+4/-3)
--- saved
+++ desired
@@ -2,9 +2,10 @@
 a
 b
-first
+one
+extra
 c
 d
 e
-second
+two
 f
 g
@@ -13,5 +14,5 @@
 i
 j
-last
+three
 k
 l`
	if got := instructionDiff(before, after, true); got != want {
		t.Fatalf("expected merged context and exact line numbers, got\n%s", got)
	}
}

func TestInstructionDiffRepeatedLinesAndEOF(t *testing.T) {
	for _, tc := range []struct{ old, next, want string }{
		{"", "a\n", "@@ -0,0 +1,1 @@\n+a"},
		{"a\n", "", "@@ -1,1 +0,0 @@\n-a"},
		{"a\n", "a", "-a\n+a\n\\ No newline at end of file"},
		{"a\nb\na\nb\na\n", "b\na\nb\na\nb\n", "(+1/-1)"},
		{"a\n", "\n\na\n\n", "(+3/-0)"},
		{"a\n", "b\n\u009b\x1b\r\n", `+\u009b\u001b\u000d`},
	} {
		if got := instructionDiff(tc.old, tc.next, true); !strings.Contains(got, tc.want) {
			t.Errorf("want %q in %s", tc.want, got)
		}
	}
	got := instructionDiff(strings.Repeat("same\nold\n", 200), strings.Repeat("same\nnew\n", 200), true)
	if strings.Count(got, "\n-old") != 200 || strings.Count(got, "\n+new") != 200 || strings.Count(got, "\n same") != 200 {
		t.Fatal("long diff was truncated or repeated lines were miscounted")
	}
}

func TestGroupedSemanticReview(t *testing.T) {
	contract := func(name, mode string, max json.Number) object {
		return object{"name": name, "type": mode, "input_schema": object{"properties": object{"code": object{"maximum": max}}}}
	}
	tool := func(current string, max json.Number) object {
		return object{"name": "Find\x1b order", "current_contract": current, "contracts": []any{contract("v1", "server_webhook", max), contract("v2", "server_webhook", "1e-400")}}
	}
	plan := object{"changes": []any{
		object{"kind": "tool", "slug": "old", "operation": "DELETE", "display_name": "Old tool", "current_contract": "v9", "contract_type": "client"},
		object{"kind": "agent", "slug": "guide", "operation": "UPDATE", "before": object{"tools": []any{object{"slug": "find"}}}, "after": object{"tools": []any{}}},
		object{"kind": "tool", "slug": "find", "operation": "UPDATE", "before": tool("v1", "9007199254740993"), "after": tool("v2", "9007199254740994")},
		object{"kind": "tool", "slug": "add", "operation": "CREATE", "after": tool("v1", "1")},
	}}
	got := semantic(plan, false)
	for _, want := range []string{"Tools\n  + add", "Webhook · v1 → v2", `~ find  Find\u001b order`, "Input schema · properties · code · maximum: 9007199254740993 → 9007199254740994", "- old  Old tool", "Client · v9", "Agents\n  ~ guide", "Tools: -find", "1 to delete.", "! Delete Tool old: IRREVERSIBLE"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, unwanted := range []string{"Models", "Apps", "1e-400", "Delete Tool find", "\x1b", "{\""} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, got)
		}
	}
	if !strings.HasSuffix(got, planSummary(plan)) {
		t.Fatal("summary and destructive warnings differ after paging")
	}
}

func TestReviewSchemaDistinguishesMissingFromNull(t *testing.T) {
	spec := func(schema object) object {
		return object{"current_contract": "v1", "contracts": []any{object{"name": "v1", "type": "client", "output_schema": schema}}}
	}
	plan := object{"changes": []any{object{"kind": "tool", "slug": "lookup", "operation": "UPDATE",
		"before": spec(object{"const": nil}), "after": spec(object{"default": nil})}}}
	got := semantic(plan, false)
	if !strings.Contains(got, "Output schema · const: null") || !strings.Contains(got, "Output schema · default: null") {
		t.Fatal(got)
	}
}

func TestReviewConnectionAndOptionalInputs(t *testing.T) {
	model := func(url, thinking string) object {
		c := object{"slug": "primary", "provider": "openai_compatible", "model": "small", "api": "chat_completions", "base_url": url, "credentials": object{"mode": "api_key", "value": "synthetic-private"}}
		if thinking != "" {
			c["thinking"] = thinking
		}
		return object{"connections": []any{c}}
	}
	plan := object{"changes": []any{
		object{"kind": "model", "slug": "basic", "operation": "UPDATE", "before": model("https://old.test/v1", "disabled"), "after": model("https://new.test/v2", ""), "credential_review": []any{object{"target": "primary", "action": "retain", "expected_version": 3}}},
		object{"kind": "app", "slug": "shop", "operation": "CREATE", "env_endpoint_changed": true, "after": object{"tool_endpoint": object{"url_source": "env", "url": "https://synthetic-private.test"}}},
	}, "optional_inputs": []any{object{"app": "blog", "var": "TOOLS_URL"}}, "missing_tool_endpoints": []any{"blog"}}
	for _, verbose := range []bool{false, true} {
		got := semantic(plan, verbose)
		for _, want := range []string{"Destination: https://old.test/v1 → https://new.test/v2", "Thinking: disabled → provider default", "Provider API key: retain basic/primary", "Webhook URL: environment", "effective env-backed address changed", "blog (TOOLS_URL)"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %s", want, got)
			}
		}
		if strings.Contains(got, "synthetic-private") || strings.Contains(got, "Output token parameter") {
			t.Fatal(got)
		}
	}
}

func TestReviewCompactionOverrides(t *testing.T) {
	before := object{"compaction": object{"model": "fast", "effort": "none"}, "agents": object{"support": object{"compaction": object{"model": "smart"}}}}
	after := object{"compaction": object{"model": "fast"}, "agents": object{"support": object{}}}
	plan := object{"changes": []any{object{"kind": "app", "slug": "shop", "operation": "UPDATE", "before": before, "after": after}}}
	for _, verbose := range []bool{false, true} {
		text := semantic(plan, verbose)
		for _, want := range []string{"Compaction: Model fast, effort none → Model fast, (default effort)", "Agent support · Compaction: Model smart, (default effort) → (inherited)"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %s in %s", want, text)
			}
		}
	}
}

func TestReviewPlanAccessAndLimits(t *testing.T) {
	app := func(requests int, tools object, models []any) object {
		agent := object{"models": object{"allowed": models}}
		if tools != nil {
			agent["tools"] = tools
		}
		return object{"plans": object{"free": object{
			"agents": object{"support": agent},
			"limits": object{"messages": requests},
		}}}
	}
	plan := object{"changes": []any{object{"kind": "app", "slug": "shop", "operation": "UPDATE",
		"before": app(1, nil, []any{"fast", "smart"}), "after": app(2, object{"allowed": []any{}}, []any{"smart", "fast"})}}}
	got := semantic(plan, false)
	if !strings.Contains(got, "Plan free · Agent support · Tools: (inherited) → (none)") || !strings.Contains(got, "Plan free · Quota messages: 1 → 2") || strings.Contains(got, "Models") {
		t.Fatal(got)
	}
}

func TestReviewConfirmedOperationCounts(t *testing.T) {
	resources := []object{{"operation": "DELETE", "changed": false}}
	for _, op := range []string{"UPDATE", "CREATE", "CREATE", "CREDENTIAL", "ARCHIVE", "RESTORE"} {
		resources = append(resources, object{"operation": op, "changed": true})
	}
	if got := appliedSummary(resources); got != "2 created · 1 updated · 1 archived · 1 restored · 1 rotated" {
		t.Fatal(got)
	}
	if got := strings.TrimSpace(semantic(object{}, false)); got != "✓ No changes. Your Stack is up to date." {
		t.Fatal(got)
	}
}

func TestPlanRuleNamesAreNotAccessStates(t *testing.T) {
	app := func(agent object) object {
		return object{"name": "Shop", "plans": object{"free": object{"agents": object{"support": agent}}}}
	}
	restricted := app(object{"default_model": "inherited", "models": object{"allowed": []any{"inherited"}}, "tools": object{"allowed": []any{object{"slug": "inherited"}}}})
	plan := object{"changes": []any{object{"kind": "app", "slug": "shop", "operation": "UPDATE", "before": restricted, "after": app(object{})}}}
	for _, verbose := range []bool{false, true} {
		text := semantic(plan, verbose)
		for _, field := range []string{"Tools", "Models", "Default Model"} {
			if !strings.Contains(text, field+": inherited → (inherited)") {
				t.Error("missing access change", field, text)
			}
		}
	}
}

func TestWebhookInvocationNameUsesToolSlug(t *testing.T) {
	tool := func(name string) object {
		hook := object{"timeout_seconds": 10}
		if name != "" {
			hook["invocation_name"] = name
		}
		return object{"name": "Lookup", "current_contract": "v1", "contracts": []any{object{"type": "server_webhook", "name": "v1", "webhook": hook}}}
	}
	for _, tc := range []struct{ before, after, want string }{{"lookup_old", "", "lookup_old → lookup (automatic)"}, {"", "lookup_new", "lookup (automatic) → lookup_new"}} {
		plan := object{"changes": []any{object{"kind": "tool", "slug": "lookup", "operation": "UPDATE", "before": tool(tc.before), "after": tool(tc.after)}}}
		for _, verbose := range []bool{false, true} {
			if got := semantic(plan, verbose); !strings.Contains(got, "Invocation name: "+tc.want) {
				t.Fatal(got)
			}
		}
	}
}
