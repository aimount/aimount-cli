package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const quotaApp = `version: 1
kind: app
slug: portal
spec:
  name: Portal
  models:
    - model: smart
      as: fast
      pricing: {multiplier: 0.000001}
      effort: {allowed: [none, high]}
    - model: smart
      pricing: {input: '0.30', output: 0, cache_write: 000.75}
  default_model: fast
  agents: [{agent: assistant}]
  quotas:
    messages: {agents: [assistant], metric: requests, period: 1h}
    price: {name: Weekly, metric: price_usd, period: 7d, visible: true}
    cost: {metric: cost_usd, period: 30d, enforcement: hard, visible: false}
  default_plan: free
  plans:
    free:
      limits: {messages: 0, price: 0, cost: 0.000001}
      models: {fast: {effort: {allowed: [high]}}}
    plus:
      name: Plus
      limits: {price: '10.50'}
      models: {fast: {effort: {default: high}}}
`

var quotaModel = strings.NewReplacer("  limits: {", `  effort: {allowed: [none, high, max], default: none}
  cost: {input: 12345678901.123456, cached_input: 0, cache_write: 1.50, output: 3, reasoning: '0.30'}
  limits: {min_output_tokens: 16, `, "      provider:", "      cost: {input: 0.000001, output: 0}\n      provider:").Replace(modelYAML)

func TestQuotaStackRoundTrip(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": quotaModel, "apps/portal.yaml": quotaApp})
	g, err := load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	want := wire(g)
	for _, fragment := range []string{
		`"limits":{"cost":"0.000001","messages":0,"price":"0"}`, `"price":"10.50"`, `"min_output_tokens":16`,
		`"cost":{"input":"0.000001","output":"0"}`, `"cached_input":"0","input":"12345678901.123456"`,
		`"pricing":{"multiplier":"0.000001"}`, `"pricing":{"cache_write":"000.75","input":"0.30","output":"0"}`,
		`"effort":{"allowed":["high"]}`, `"effort":{"default":"high"}`,
		`"messages":{"agents":["assistant"],"metric":"requests"`, `"price":{"metric":"price_usd","name":"Weekly"`,
		`"plus":{"limits":{"price":"10.50"}`,
	} {
		if !strings.Contains(want, fragment) {
			t.Errorf("missing %s in %s", fragment, want)
		}
	}
	for _, kind := range []string{"app", "model"} {
		r := g.group(kind)[0]
		spec := wire(r["spec"])
		withExtra := strings.NewReplacer(`"input":`, `"future":"never-output","input":`, `"effort":{`, `"effort":{"extra":"never-output",`, `"metric":`, `"generation":"never-output","metric":`).Replace(spec)
		for _, field := range []string{"before", "after", ""} {
			out, err := remoteSpecResponse(t, kind, withExtra, field)
			if err != nil || wire(out) != spec {
				t.Fatalf("%s %s: %v %s", kind, field, err, wire(out))
			}
			r["spec"] = out
		}
	}
	files, err := render(g, map[string]string{"model/smart/primary/key": "OPENAI_TEST"})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, files)
	again, err := load(root, nil, false)
	if err != nil || wire(again) != want {
		t.Fatal("pull changed graph", err, files)
	}
}

func TestQuotaPlanEffortWithRemoteModel(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		policy string
		valid  bool
	}{
		{"allowed: [high]", true}, {"allowed: [max]", false}, {"default: low", false},
	} {
		writeFiles(t, root, map[string]string{"apps/portal.yaml": strings.Replace(quotaApp, "allowed: [high]", tc.policy, 1)})
		if _, err := load(root, nil, false); (err == nil) != tc.valid {
			t.Errorf("%q: expected valid=%v: %v", tc.policy, tc.valid, err)
		}
	}
}

func TestQuotaInvalidConfiguration(t *testing.T) {
	root := t.TempDir()
	for _, tc := range [][2]string{
		{"price: 0,", "price: null,"}, {"price: 0,", "price: 1e2,"}, {"price: 0,", "price: 0x10,"}, {"price: 0,", "price: -0,"}, {"price: 0,", "price: 0.0000001,"},
		{"messages: 0", "missing: 0"}, {"messages: 0", "messages: '0'"}, {"messages: 0", "messages: 0.5"}, {"messages: 0", "messages: 1.0"}, {"messages: 0", "messages: 1e3"}, {"messages: 0", "messages: 0, messages: 1"},
		{"price: 0,", "price: 123456789012345678901234567890123,"}, {"price: 0,", "price: &a 0,"},
		{"agents: [assistant]", "agents: []"}, {"metric: requests", "metric: requests, enforcement: soft"}, {"name: Weekly", "display_name: Weekly"}, {"name: Plus", "name: Plus\n      display_name: Old"}, {"{price: '10.50'}", "[{agents: [assistant], requests: 1, period: 1m}]"},
		{"multiplier: 0.000001", "multiplier: 1, input: 2, output: 3"}, {"multiplier: 0.000001", "multiplier: '-1'"}, {"cached_input: 0", "cached_input: 0.0000001"}, {"input: 0.000001, output: 0", "input: 0"},
		{"min_output_tokens: 16", "min_output_tokens: 0"}, {"min_output_tokens: 16", "min_output_tokens: 1025"}, {"      cost:", "      effort: {allowed: [high]}\n      cost:"},
		{"provider: openai", "provider: openai_compatible\n      api: chat_completions\n      base_url: https://example.test\n      thinking: disabled"},
		{", default: none", ""}, {"[none, high, max]", "[none, high, high]"}, {"[none, high, max]", "[none, high, turbo]"}, {"[none, high]", "[high, max]"}, {"[none, high]", "[none, low]"}, {"allowed: [none, high]", "default: high"}, {"[high]", "[max]"}, {"default: high", "default: max"}, {"default: high", "selectable: true"}, {"models: {fast:", "models: {ghost:"},
	} {
		model, app := strings.Replace(quotaModel, tc[0], tc[1], 1), strings.Replace(quotaApp, tc[0], tc[1], 1)
		if model == quotaModel && app == quotaApp {
			t.Fatalf("missing fixture %s", tc[0])
		}
		writeFiles(t, root, map[string]string{"models/smart.yaml": model, "apps/portal.yaml": app})
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("accepted %s -> %s", tc[0], tc[1])
		}
	}
}

func TestQuotaRouteCoverage(t *testing.T) {
	root := t.TempDir()
	model := strings.Replace(modelYAML, "  connections:", "  connections:\n    - slug: backup\n      name: Backup\n      provider: openai\n      model: test\n      cost: {input: 0, output: 1}\n      credentials: {api_key: {var: BACKUP}}", 1)
	app := `version: 1
kind: app
slug: portal
spec:
  name: Portal
  models:
    - {model: smart, as: fixed, pricing: {input: 0, output: 0}}
    - {model: smart, as: derived, pricing: {multiplier: 1}}
  default_model: fixed
  agents: [{agent: assistant}, {agent: form, models: [fixed]}]
  quotas:
    usage:
      metric: price_usd
      period: 1h
`
	for _, tc := range []struct {
		extra string
		valid bool
	}{
		{"", false},
		{"      agents: [form]", true},
		{"  plans: {only: {agents: {assistant: {input: false}}}}", true},
		{"  plans: {only: {agents: {assistant: {models: {allowed: [fixed]}}}}}", true},
		{"  plans: {only: {}}", false},
	} {
		writeFiles(t, root, map[string]string{"models/smart.yaml": model, "apps/portal.yaml": app + tc.extra})
		if _, err := load(root, nil, false); (err == nil) != tc.valid {
			t.Errorf("%q: expected valid=%v: %v", tc.extra, tc.valid, err)
		}
	}
}

func TestQuotaRetirementPlan(t *testing.T) {
	body := `{"version":1,"read_set":` + validReadSetJSON + `,"changes":[{"kind":"app","slug":"portal","operation":"UPDATE","before":{"quotas":{"week":{"metric":"price_usd","period":"7d"}}},"after":{"quotas":{"week":{"metric":"price_usd","period":"30d"}}}}],"quota_resets":[{"app":"portal","key":"week","reason":"period_changed","before":"7d","after":"30d","extra":"never-output"},{"app":"portal","key":"old","reason":"removed"}]}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	plan, err := c.request(t.Context(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
	if err != nil || len(list(plan["quota_resets"])) != 2 || strings.Contains(wire(plan), "never-output") {
		t.Fatal(err, wire(plan))
	}
	for _, verbose := range []bool{false, true} {
		text := semantic(plan, verbose)
		for _, want := range []string{"portal/week", "period_changed", "7d → 30d", "portal/old", "removed", "usage", "Grants"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %s in %s", want, text)
			}
		}
	}
	delete(plan, "quota_resets")
	if strings.Contains(semantic(plan, false), "Grants") {
		t.Fatal("invented a reset")
	}
}
