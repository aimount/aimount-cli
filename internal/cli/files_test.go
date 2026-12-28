package cli

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestAppExecutionLimits(t *testing.T) {
	local := object{"agent": "help", "max_steps": json.Number("1")}
	s := object{"name": "Support", "max_concurrent_runs": json.Number("3"), "models": []any{object{"model": "fast"}}, "agents": []any{local, object{"agent": "help", "as": "returns"}}}
	if err := caught(func() {
		api := appSpec(s, "app")
		pulled := authoredApp("support", remoteApp(api, false, false), nil)
		if !numberIs(pulled["max_concurrent_runs"], 3) || !numberIs(obj(pulled["agents"].([]any)[0])["max_steps"], 1) || obj(pulled["agents"].([]any)[1])["max_steps"] != nil {
			t.Fatal(pulled)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{json.Number("0"), json.Number("101"), json.Number("1.5"), nil} {
		local["max_steps"] = bad
		if caught(func() { appSpec(s, "app") }) == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func inspect(root string) (pullSnapshot, error) {
	return readPullSnapshot(context.Background(), root, true)
}

const modelYAML = `version: 1
kind: model
slug: smart
spec:
  name: Smart
  limits: {context_window_tokens: 8192, max_output_tokens: 1024}
  capabilities: {input_modalities: [text], output_modalities: [text]}
  connections:
    - slug: primary
      name: Primary
      provider: openai
      model: test
      credentials: {api_key: {var: OPENAI_TEST}}
`

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, text := range files {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStrictYAMLAndExactNumbers(t *testing.T) {
	for _, raw := range []string{"a: 1\na: 2", "a: &x [1]\nb: *x", "a: !!str value", "a: !custom value", "a: .nan", "a: 1\n---\nb: 2", "a:\t1", "[1]", "? [a, b]\n: c"} {
		if _, err := parseYAML(raw, "safe.yaml"); err == nil {
			t.Errorf("accepted invalid YAML %q", raw)
		}
	}
	for _, raw := range []string{"!!str a: value", "&key a: value"} {
		if _, e := parseYAML(raw, "safe.yaml"); e == nil {
			t.Errorf("tag/anchor key accepted")
		}
	}
	m, err := parseYAML("const: 9007199254740993\nminimum: 1e-400\nexamples: [9007199254740993.1, -0e-400]\n", "schema.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if m["const"] != json.Number("9007199254740993") || m["minimum"] != json.Number("1e-400") {
		t.Fatal("numeric literal changed")
	}
	if strings.Contains(wire("a\u009b\x1b"), "\u009b") {
		t.Fatal("raw C1 terminal control")
	}
}

func TestCompleteLoadBeforeSecretsAndRoundTrip(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, "agents/support/agent.yaml": "version: 1\nkind: agent\nslug: support\nspec:\n  name: Support\n  tools: []\n"})
	if _, err := load(root, map[string]string{"OPENAI_TEST": ""}, false); err == nil || !strings.Contains(err.Error(), "instruction.md") {
		t.Fatal("missing instruction accepted", err)
	}
	writeFiles(t, root, map[string]string{"agents/support/instruction.md": "Help\n"})
	g, err := load(root, map[string]string{"OPENAI_TEST": "synthetic-secret"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire(g), "synthetic-secret") || len(g.inputs) != 1 || g.inputs[0].locator != "OPENAI_TEST" {
		t.Fatal("planning must separate inputs from the declarative graph")
	}
	inv, err := inspect(root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := render(g, inv.locators)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire(files), "synthetic-secret") {
		t.Fatal("secret exported")
	}
	other := t.TempDir()
	writeFiles(t, other, files)
	if _, err := load(other, nil, false); err != nil {
		t.Fatal(err)
	}
	for _, fraction := range []string{"1.0000000000000001", "1e-400", "9007199254740993.1"} {
		writeFiles(t, root, map[string]string{"models/smart.yaml": strings.Replace(modelYAML, "max_output_tokens: 1024", "max_output_tokens: "+fraction, 1)})
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("fraction %s accepted", fraction)
		}
	}
}

func TestSchemaGrammarLiteralBounds(t *testing.T) {
	for _, value := range []string{"{multipleOf: 1e-400}", "{minimum: -1e-400, maximum: 1e308}", "{minItems: 9007199254740993}", "{minItems: 1.00e2}", "{minItems: -0e-400}", "{enum: [1e-400, 2e-400]}", "{const: {multipleOf: 0, minItems: 1e-400}}"} {
		m, err := parseYAML(value, "schema")
		if err != nil {
			t.Fatal(err)
		}
		if err := validateSchema(m, "schema"); err != nil {
			t.Errorf("rejected %s: %v", value, err)
		}
	}
	for _, value := range []string{"{$ref: 'https://not-read.example/schema'}", "{type: unsupported}", "{minItems: -1}", "{pattern: '['}", "{multipleOf: 1e400}", "{multipleOf: 0e-400}", "{multipleOf: -1e-400}", "{minItems: 9007199254740993.1}", "{minItems: 1e-400}"} {
		m, err := parseYAML(value, "schema")
		if err != nil {
			continue
		}
		if err := validateSchema(m, "schema"); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
}

func TestDiscoveryAggregatesAndPreservesOrphans(t *testing.T) {
	root := t.TempDir()
	if _, err := load(root, nil, false); err == nil {
		t.Fatal("empty accepted")
	}
	writeFiles(t, root, map[string]string{"models/a.yaml": "broken", "models/b.yaml": "broken", "agents/orphan/instruction.md": "orphan", "notes.txt": "kept"})
	_, err := load(root, nil, false)
	if err == nil || !strings.Contains(err.Error(), "a.yaml") || !strings.Contains(err.Error(), "b.yaml") {
		t.Fatal(err)
	}
	want := []string{"agents/orphan/instruction.md", "models/a.yaml", "models/b.yaml"}
	managed, err := snapshotPull(context.Background(), root)
	if got := slices.Sorted(maps.Keys(managed)); err != nil || !slices.Equal(got, want) {
		t.Fatalf("managed files: got %v, want %v", got, want)
	}
	if _, err := inspect(root); err == nil || !strings.Contains(err.Error(), "models/a.yaml: expected mapping") {
		t.Fatalf("inspect must reject the malformed model: %v", err)
	}
}

func TestPullReservesExistingVariables(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{}
	for _, slug := range []string{"a", "b", "c"} {
		files["models/"+slug+".yaml"] = strings.Replace(modelYAML, "slug: smart", "slug: "+slug, 1)
	}
	writeFiles(t, root, files)
	g, err := load(root, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	const base = "AIMOUNT_MODEL_1_B_7_PRIMARY_KEY"
	locs := map[string]string{"model/a/primary/key": base, "model/c/primary/key": base + "_2"}
	rendered, err := render(g, locs)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, rendered)
	snap, err := inspect(root)
	if err != nil {
		t.Fatal(err)
	}
	if snap.locators["model/b/primary/key"] != base+"_3" || snap.locators["model/a/primary/key"] != base || snap.locators["model/c/primary/key"] != base+"_2" {
		t.Fatal("unexpected locator reuse", snap.locators)
	}
	again, err := render(g, snap.locators)
	if err != nil || !maps.Equal(again, rendered) {
		t.Fatal("unstable pull", err)
	}
}

func TestCanonicalPullModel(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML})
	g, e := load(root, nil, false)
	if e != nil {
		t.Fatal(e)
	}
	f, e := render(g, nil)
	if e != nil {
		t.Fatal(e)
	}
	want := `version: 1
kind: model
slug: smart
spec:
  name: Smart
  limits:
    context_window_tokens: 8192
    max_output_tokens: 1024
  capabilities:
    input_modalities:
      - text
    output_modalities:
      - text
  connections:
    - slug: primary
      name: Primary
      enabled: true
      route_weight: 1
      provider: openai
      model: test
      credentials:
        api_key:
          var: AIMOUNT_MODEL_5_SMART_7_PRIMARY_KEY
`
	if f["models/smart.yaml"] != want {
		t.Fatalf("canonical model differs:\n%s", f["models/smart.yaml"])
	}
}

func TestAuthoredModelRejectsToolCallingOverride(t *testing.T) {
	root := t.TempDir()
	yaml := strings.Replace(modelYAML, "output_modalities: [text]", "output_modalities: [text], tool_calling: false", 1)
	writeFiles(t, root, map[string]string{"models/smart.yaml": yaml})
	if _, err := load(root, nil, false); err == nil {
		t.Fatal("accepted a model-level tool switch")
	}
}

func TestAuthoredModelConnectionProviderOptions(t *testing.T) {
	for _, route := range []struct {
		name, yaml string
	}{
		{"native OpenAI", modelYAML},
		{"compatible Responses", strings.Replace(modelYAML, "provider: openai\n", "provider: openai_compatible\n      api: responses\n      base_url: https://provider.example/v1\n", 1)},
		{"compatible Chat Completions", strings.Replace(modelYAML, "provider: openai\n", "provider: openai_compatible\n      api: chat_completions\n      base_url: https://provider.example/v1\n", 1)},
	} {
		for _, tc := range []struct {
			field, value string
			valid        bool
		}{
			{"thinking", "disabled", true},
			{"output_token_parameter", "max_tokens", true},
			{"thinking", "enabled", false},
			{"output_token_parameter", "max_completion_tokens", false},
			{"thinking", "null", false},
			{"output_token_parameter", "null", false},
			{"thinking", `""`, false},
			{"output_token_parameter", `""`, false},
			{"thinking", "false", false},
			{"output_token_parameter", "1", false},
		} {
			chat := route.name == "compatible Chat Completions"
			if !chat && !tc.valid {
				continue
			}
			t.Run(route.name+"/"+tc.field+"="+tc.value, func(t *testing.T) {
				root := t.TempDir()
				yaml := strings.Replace(route.yaml, "      model:", "      "+tc.field+": "+tc.value+"\n      model:", 1)
				writeFiles(t, root, map[string]string{"models/smart.yaml": yaml})
				g, err := load(root, nil, false)
				if !tc.valid || !chat {
					if err == nil {
						t.Fatal("accepted invalid authored Model Connection field")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				connection := objects(obj(g.Models[0]["spec"])["connections"])[0]
				if connection[tc.field] != tc.value || len(fields(connection, "thinking", "output_token_parameter")) != 1 {
					t.Fatal("desired Connection lost its setting or supplied a default", connection)
				}
			})
		}
	}
}

func TestStrictSpecMappingAndPrivateYAMLDiagnostics(t *testing.T) {
	for _, spec := range []string{"[name]", "42", "{credential: synthetic-private-value}"} {
		root := t.TempDir()
		writeFiles(t, root, map[string]string{"models/smart.yaml": "version: 1\nkind: model\nslug: smart\nspec: " + spec + "\n"})
		_, e := load(root, nil, false)
		if e == nil {
			t.Fatal("non-map or unknown spec accepted")
		}
		if strings.Contains(e.Error(), "synthetic-private-value") {
			t.Fatal("private input in diagnostic")
		}
	}
}

func TestSchemaDataOverflowRoundTripWithoutExplicitTags(t *testing.T) {
	for _, literal := range []string{"1e400", "1e10000", "1e-10000", "900719925474099312345678901234567890"} {
		m, e := parseYAML("const: "+literal, "schema")
		if e != nil {
			t.Fatal(e)
		}
		if m["const"] != json.Number(literal) {
			t.Errorf("numeric data %s decoded as %T", literal, m["const"])
		}
		s := yamlString(m)
		if strings.Contains(s, "!!") {
			t.Errorf("explicit tag exported for %s", literal)
		}
		again, e := parseYAML(s, "schema")
		if e != nil || wire(again) != wire(m) {
			t.Errorf("literal %s changed: %v %s", literal, e, s)
		}
	}
}

func TestYAMLOverflowDecimalSyntaxRemainsNumeric(t *testing.T) {
	for _, tc := range [][2]string{{"+1e400", "1e400"}, {".1e400", "0.1e400"}, {"-.1e400", "-0.1e400"}, {"1.e400", "1.0e400"}} {
		m, e := parseYAML("const: "+tc[0], "schema")
		if e != nil || m["const"] != json.Number(tc[1]) {
			t.Errorf("overflow %s changed: %T %v", tc[0], m["const"], e)
		}
	}
	if _, e := parseYAML("900719925474099312345678901234567890: value", "schema"); e == nil {
		t.Fatal("numeric mapping key accepted")
	}
}

func TestYAML12NumericSpellingMatchesOracle(t *testing.T) {
	for _, s := range []string{"1_000", "0b101", "0x_1", "1_000.0", "0XFF", "0O77"} {
		m, e := parseYAML("const: "+s, "schema")
		if e != nil || m["const"] != s {
			t.Errorf("YAML1.2 scalar %s changed: %T %v", s, m["const"], e)
		}
	}
}

func TestYAML12RawScalarClassificationAndKeys(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want any
	}{
		{"0x10000000000000000", json.Number("18446744073709551616")},
		{"0x10000000000000000000000000", json.Number("1267650600228229401496703205376")},
		{"0o100000000000000000000000", json.Number("590295810358705651712")},
		{"-0x10", "-0x10"}, {"+0o10", "+0o10"}, {"-0o10", "-0o10"}, {"+0x10", "+0x10"},
		{"1_000", "1_000"}, {"0b101", "0b101"}, {"+0123", json.Number("123")}, {"-0123", json.Number("-123")},
		{"1e400", json.Number("1e400")}, {"+1e400", json.Number("1e400")}, {"-.1e400", json.Number("-0.1e400")},
		{"true", true}, {"FALSE", false}, {"null", nil}, {"~", nil}, {"2026-10-10", "2026-10-10"},
	} {
		m, e := parseYAML("value: "+tc.raw, "oracle.yaml")
		if e != nil || m["value"] != tc.want {
			t.Errorf("raw %s changed: got %T %v", tc.raw, m["value"], e)
		}
	}
	for _, key := range []string{"1_000", "-0x10", "+0o10", "0b101", "2026-10-10"} {
		m, e := parseYAML(key+": value", "oracle.yaml")
		if e != nil || m[key] != "value" {
			t.Errorf("valid string mapping key %s rejected: %v", key, e)
		}
	}
	for _, key := range []string{"0x10000000000000000", "0o100000000000000000000000", "1e400", "+0123", "true", "null"} {
		if _, e := parseYAML(key+": value", "oracle.yaml"); e == nil {
			t.Errorf("nonstring mapping key %s accepted", key)
		}
	}
}

func TestYAMLRenderingPreservesInferredStringTypes(t *testing.T) {
	schema := object{"const": "1e400", "enum": []any{"1e400", "1e10000", "0x10000000000000000", "0o100000000000000000000000", "true", "null", ".nan", "+0123", "-.1e400"}, "properties": object{"1e400": object{"const": "1e400"}, "0x10000000000000000": object{"const": "true"}, "1_000": object{}}}
	rendered := yamlString(schema)
	again, e := parseYAML(rendered, "schema.yaml")
	if e != nil || wire(again) != wire(schema) {
		t.Fatal("rendered string became a different type", e)
	}
	if _, ok := again["const"].(string); !ok {
		t.Fatal("string const became a number")
	}
}

func TestSchemaGoRegexpDialect(t *testing.T) {
	for _, site := range []string{"pattern", "patternProperties"} {
		t.Run(site, func(t *testing.T) {
			for _, pattern := range []string{`^[a-z][a-z0-9_]*$`, `\p{L}+`, `(?P<word>[[:alpha:]]+)`, `(?<word>\w+)`, `(?i:hello)`, ""} {
				schema := object{"pattern": pattern}
				if site == "patternProperties" {
					schema = object{"patternProperties": object{pattern: object{"type": "string"}}}
				}
				before := wire(schema)
				if err := validateSchema(schema, "tools/lookup/contracts/v1.yaml"); err != nil {
					t.Fatalf("supported Go regexp rejected: %v", err)
				}
				if wire(schema) != before {
					t.Fatal("authored pattern changed during validation")
				}
				rendered := yamlString(schema)
				again, err := parseYAML(rendered, "tools/lookup/contracts/v1.yaml")
				if err != nil || wire(again) != before {
					t.Fatal("authored pattern changed during rendering", err)
				}
			}
			for _, pattern := range []string{`(?=synthetic-private)`, `(?<=synthetic-private)b`, `(?<!synthetic-private)b`, `(synthetic-private)\1`, `[synthetic-private`} {
				schema := object{"pattern": pattern}
				if site == "patternProperties" {
					schema = object{"patternProperties": object{pattern: object{}}}
				}
				err := validateSchema(schema, "tools/lookup/contracts/v1.yaml")
				if err == nil {
					t.Fatal("unsupported or malformed Go regexp accepted")
				}
				fileErr, ok := err.(*FileError)
				if !ok || fileErr.Diagnostic.Category != "schema" || fileErr.Diagnostic.File != "tools/lookup/contracts/v1.yaml" || !strings.Contains(fileErr.Diagnostic.Message, "Go regexp") || !strings.Contains(fileErr.Diagnostic.Message, site) {
					t.Fatalf("missing safe location-bound Go regexp explanation: %v", err)
				}
				if strings.Contains(err.Error(), "synthetic-private") || strings.Contains(wire(fileErr.Diagnostic), "synthetic-private") {
					t.Fatal("authored regex disclosed in diagnostics")
				}
			}
		})
	}
}

func TestSchemaGoRegexpChecksOnlySchemaKeywords(t *testing.T) {
	for _, schema := range []object{
		{"const": object{"pattern": "(?=literal data)", "patternProperties": object{"(?=literal key)": true}}},
		{"enum": []any{object{"pattern": "(?=literal data)"}}},
	} {
		if err := validateSchema(schema, "schema.yaml"); err != nil {
			t.Fatal("literal schema data interpreted as a regexp", err)
		}
	}
	for _, schema := range []object{
		{"properties": object{"safe": object{"pattern": "(?=synthetic-private)"}}},
		{"items": object{"patternProperties": object{"(?=synthetic-private)": true}}},
	} {
		err := validateSchema(schema, "nested.yaml")
		if err == nil || !strings.Contains(err.Error(), "Go regexp") || strings.Contains(err.Error(), "synthetic-private") {
			t.Fatal("nested regexp validation is not safe", err)
		}
	}
}

func TestExactIntegerAndSchemaCharacterization(t *testing.T) {
	for _, sign := range []string{"", "-"} {
		for _, coefficient := range []string{"0", "0.000", "1", "1.00", "10.01", "100.000", "1.0000000000000001", "9007199254740993.1", "1024.0000000000000001", "30.0000000000000001", "819200", "1.024"} {
			for _, exponent := range []string{"", "e0", "e1", "e-1", "e2", "e-2", "e308", "e400", "e-400", "e-1000"} {
				literal := sign + coefficient + exponent
				n := json.Number(literal)
				d, p, neg, _ := decimalParts(n)
				whole := p.Sign() >= 0 || d == "0"
				f, e := strconv.ParseFloat(literal, 64)
				finite := e == nil || f == 0
				want := whole && finite && (!neg || d == "0")
				m, err := parseYAML("minItems: "+literal, "schema")
				if err != nil {
					t.Fatal(err)
				}
				err = validateSchema(m, "schema")
				if (err == nil) != want {
					t.Errorf("schema %s: want %v: %v", literal, want, err)
				}
				_, ok := exactInt(n, maxSafe, 1)
				wantField := whole && f >= 1 && f <= float64(maxSafe) && finite
				if ok != wantField {
					t.Errorf("integer %s: want %v got %v", literal, wantField, ok)
				}
			}
		}
	}
}

const appYAML = `version: 1
kind: app
slug: product
spec:
  name: Product assistant
  models: []
  agents: []
`

// paperdeskYAML is the canonical pull form of paperdeskAuthored: dictionaries
// and sets sorted, omitted local Agent models/default_model kept omitted.
const paperdeskYAML = `version: 1
kind: app
slug: paperdesk
spec:
  name: Paperdesk Assistant
  models:
    - model: economy_model
      as: fast
    - model: reasoning_model
      as: smart
  default_model: fast
  agents:
    - agent: form_assistant
      as: form
      models:
        - fast
      storages:
        - document_templates
    - agent: main_assistant
      as: main
      storages:
        - document_templates
        - product_documentation
      memory: read_write
    - agent: form_assistant
      as: text
      models:
        - fast
        - smart
      default_model: fast
      storages: []
      memory: none
  quotas:
    forms:
      agents:
        - form
        - text
      metric: requests
      period: 1m
    messages:
      agents:
        - main
      metric: requests
      period: 1m
  default_plan: free
  plans:
    free:
      agents:
        main:
          input: false
      limits:
        forms: 10
    plus:
      name: Plus
      agents:
        main:
          models:
            allowed:
              - fast
          default_model: fast
          tools:
            allowed:
              - documents_read
          memory: read
      limits:
        forms: 100
        messages: 10
    pro:
      agents:
        main:
          default_model: smart
          tools:
            allowed: []
          memory: read_write
      limits: {}
`

const paperdeskAuthored = `version: 1
kind: app
slug: paperdesk
spec:
  name: Paperdesk Assistant
  models:
    - {model: reasoning_model, as: smart}
    - {model: economy_model, as: fast}
  default_model: fast
  agents:
    - as: main
      memory: read_write
      agent: main_assistant
      storages: [product_documentation, document_templates]
    - agent: form_assistant
      as: form
      models: [fast]
      storages: [document_templates]
    - agent: form_assistant
      as: text
      models: [smart, fast]
      default_model: fast
      storages: []
      memory: none
  quotas:
    messages: {agents: [main], metric: requests, period: 1m}
    forms: {agents: [text, form], metric: requests, period: 1m}
  default_plan: free
  plans:
    free:
      agents:
        main: {input: false}
      limits: {forms: 10}
    plus:
      name: Plus
      agents:
        main:
          default_model: fast
          models: {allowed: [fast]}
          memory: read
          tools: {allowed: [documents_read]}
      limits: {messages: 10, forms: 100}
    pro:
      agents:
        main: {memory: read_write, default_model: smart, tools: {allowed: []}}
      limits: {}
`

func TestAppFilesStrictFixedDepthAndCanonical(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/renamed.yaml": appYAML, "apps/example/deeper.yaml": "broken", "apps/ignored.yml": "broken"})
	g, err := load(root, nil, false)
	if err != nil || !strings.Contains(wire(g), `"apps":[{"archived":false,"slug":"product","spec":{"agents":{},"models":{},"name":"Product assistant"}}]`) {
		t.Fatal("empty App not discovered", err, wire(g))
	}
	i, err := inspect(root)
	if err != nil || wire(slices.Sorted(maps.Keys(i.files))) != `["apps/renamed.yaml"]` {
		t.Fatal("wrong App discovery", i.files, err)
	}
	files, err := render(g, nil)
	if err != nil || files["apps/product.yaml"] != appYAML {
		t.Fatal("noncanonical App", files, err)
	}
	archived := strings.Replace(appYAML, "spec:", "archived: true\nspec:", 1)
	writeFiles(t, root, map[string]string{"apps/renamed.yaml": archived})
	g, err = load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	files, err = render(g, nil)
	if err != nil || files["apps/product.yaml"] != archived {
		t.Fatal("archived lifecycle lost", files, err)
	}
	for _, raw := range []string{
		strings.Replace(appYAML, "  agents: []\n", "", 1),
		strings.Replace(appYAML, "  models: []\n", "", 1),
		strings.Replace(appYAML, "agents: []", "agents: null", 1),
		strings.Replace(appYAML, "agents: []", "agents: {main: {agent: main, id: agt_0123456789ABCDEF}}", 1),
		strings.Replace(appYAML, "agents: []", "agents: {Main: {agent: main}}", 1),
		strings.Replace(appYAML, "agents: []", "agents: {main: {agent: {slug: main}}}", 1),
		strings.Replace(appYAML, "agents: []", "agents: []\n  description: unsupported", 1),
		strings.Replace(appYAML, "agents: []", "agents: []\n  type: assistant", 1),
		strings.Replace(appYAML, "agents: []", "agents: []\n  archived: true", 1),
		strings.Replace(appYAML, "spec:", "archived: 1\nspec:", 1),
		strings.Replace(appYAML, "slug: product", "slug: Product", 1),
		strings.Replace(appYAML, "slug: product", "name: product", 1),
		strings.Replace(appYAML, "name: Product assistant", "display_name: Product assistant", 1),
		strings.Replace(appYAML, "name: Product assistant", "name: ' '", 1),
	} {
		writeFiles(t, root, map[string]string{"apps/renamed.yaml": raw})
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("invalid App accepted: %s", raw)
		}
	}
	writeFiles(t, root, map[string]string{"apps/renamed.yaml": appYAML, "apps/duplicate.yaml": appYAML})
	if _, err := load(root, nil, false); err == nil {
		t.Fatal("duplicate App technical name accepted")
	}
}

func TestAppBindingDefaultsAndRenames(t *testing.T) {
	root := t.TempDir()
	yaml := strings.Replace(appYAML, "models: []\n  agents: []", "models: [{model: fast}]\n  agents: [{agent: support}]", 1)
	writeFiles(t, root, map[string]string{"apps/product.yaml": yaml})
	g, err := load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	spec := obj(g.Apps[0]["spec"])
	obj(obj(obj(spec["agents"])["support"])["agent"])["slug"] = "customer_support"
	files, err := render(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := files["apps/product.yaml"]
	if !strings.Contains(out, "- agent: customer_support\n      as: support") || strings.Count(out, "as:") != 1 {
		t.Fatal(out)
	}
	writeFiles(t, root, files)
	again, err := load(root, nil, false)
	if err != nil || wire(again) != wire(g) {
		t.Fatal("local name lost after rename", err)
	}
	for _, bad := range []string{"[support]", "[{agent: support}, {agent: backup, as: support}]", "{support: {agent: support}}"} {
		writeFiles(t, root, map[string]string{"apps/product.yaml": strings.Replace(yaml, "[{agent: support}]", bad, 1)})
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestAppLocalKeysRoundTripCanonically(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/paperdesk.yaml": paperdeskAuthored})
	g, err := load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	main := wire(obj(obj(obj(g.Apps[0]["spec"])["agents"])["main"]))
	if main != `{"agent":{"slug":"main_assistant"},"memory":"read_write","storages":[{"slug":"document_templates"},{"slug":"product_documentation"}]}` {
		t.Fatal("inheriting local Agent gained models/default or lost name-only refs", main)
	}
	files, err := render(g, nil)
	if err != nil || files["apps/paperdesk.yaml"] != paperdeskYAML {
		t.Fatal("noncanonical App", err, files["apps/paperdesk.yaml"])
	}
	writeFiles(t, root, map[string]string{"apps/paperdesk.yaml": paperdeskYAML})
	again, err := load(root, nil, false)
	if err != nil || wire(again) != wire(g) {
		t.Fatal("canonical App did not round-trip", err)
	}
}

func TestAppCompactionRoundTrip(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/product.yaml": `version: 1
kind: app
slug: product
spec:
  name: Product
  models: [{model: economy, as: fast}, {model: reasoning, as: smart}]
  default_model: smart
  compaction: {model: fast, effort: none}
  agents:
    - {agent: support, models: [smart]}
    - {agent: support, as: analyst, models: [smart], compaction: {model: fast}}
    - {agent: support, as: editor, compaction: {effort: low}}
`})
	g, err := load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	spec := obj(g.Apps[0]["spec"])
	agents := obj(spec["agents"])
	if wire(spec["compaction"]) != `{"effort":"none","model":"fast"}` ||
		wire(agents["support"]) != `{"agent":{"slug":"support"},"models":["smart"]}` ||
		wire(agents["analyst"]) != `{"agent":{"slug":"support"},"compaction":{"model":"fast"},"models":["smart"]}` ||
		wire(agents["editor"]) != `{"agent":{"slug":"support"},"compaction":{"effort":"low"}}` {
		t.Fatal("compaction changed authored policy or ordinary access", wire(spec))
	}
	want := wire(g)
	withExtra := strings.ReplaceAll(wire(spec), `"compaction":{`, `"compaction":{"future_secret":"never-output",`)
	for _, field := range []string{"before", "after", ""} {
		out, err := remoteSpecResponse(t, "app", withExtra, field)
		if err != nil || wire(out) != wire(spec) {
			t.Fatalf("%s: %v %s", field, err, wire(out))
		}
		g.Apps[0]["spec"] = out
	}
	files, err := render(g, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, files)
	again, err := load(root, nil, false)
	if err != nil || wire(again) != want {
		t.Fatal("pull changed compaction", err, files)
	}
}

func TestAppCompactionRejectsInvalidPolicies(t *testing.T) {
	root := t.TempDir()
	for _, policy := range []string{"null", "{}", "[]", "fast", "{model: ''}", "{model: economy_model}", "{model: missing}", "{model: null, effort: low}", "{effort: ''}", "{effort: turbo}", "{effort: {default: high}}", "{model: fast, effort: null}", "{model: fast, extra: true}"} {
		for _, yaml := range []string{paperdeskAuthored + "  compaction: " + policy + "\n", strings.Replace(paperdeskAuthored, "as: form", "as: form\n      compaction: "+policy, 1)} {
			writeFiles(t, root, map[string]string{"apps/paperdesk.yaml": yaml})
			if _, err := load(root, nil, false); err == nil {
				t.Errorf("accepted %s", policy)
			}
		}
	}
}

func TestAppLocalValidationNamesTheField(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct{ old, new, want string }{
		// Effective defaults resolve exactly like the API domain.
		{"      default_model: fast\n      storages: []\n", "      storages: []\n", ""},
		{"    - model: reasoning_model\n      as: smart\n  default_model: fast\n  agents:\n    - agent: form_assistant\n      as: form\n      models:\n        - fast\n", "    - model: reasoning_model\n      as: smart\n    - model: turbo_model\n      as: turbo\n  default_model: turbo\n  agents:\n    - agent: form_assistant\n      as: form\n      models:\n        - fast\n        - smart\n", "spec.agents.form.default_model: required because spec.default_model is not in this local Agent's models"},
		{"    - model: reasoning_model\n      as: smart\n  default_model: fast\n", "    - model: reasoning_model\n      as: smart\n    - model: turbo_model\n      as: turbo\n  default_model: turbo\n", ""},
		{"      models:\n        - fast\n      storages:\n        - document_templates\n", "      models:\n        - fast\n      default_model: smart\n", "spec.agents.form.default_model: smart is not in the local Agent's models"},
		{"              - fast\n          default_model: fast\n", "              - fast\n          default_model: smart\n", "spec.plans.plus.agents.main.default_model: smart is not in models.allowed"},
		{"              - fast\n          default_model: fast\n", "              - fast\n          input: false\n          default_model: smart\n", ""},
		{"            allowed:\n              - fast\n          default_model: fast\n", "            allowed:\n              - smart\n", "spec.plans.plus.agents.main.default_model: required because inherited default fast is not in models.allowed"},
		{"            allowed:\n              - fast\n          default_model: fast\n", "            allowed:\n              - smart\n          input: false\n", ""},
		{"            allowed:\n              - fast\n          default_model: fast\n", "            allowed:\n              - fast\n", ""},
		{"        main:\n          input: false\n", "        form:\n          default_model: smart\n          input: false\n", "spec.plans.free.agents.form.default_model: smart is not in the local Agent's models"},
		{"        main:\n          input: false\n", "        main:\n          default_model: turbo\n", "spec.plans.free.agents.main.default_model: unknown local key turbo"},
		{"        main:\n          input: false\n", "        ghost:\n          input: false\n", "spec.plans.free.agents.ghost: unknown local Agent key"},
		{"  default_model: fast\n  agents:", "  agents:", "spec.default_model: required with two or more Models"},
		{"  default_plan: free\n", "", "spec.default_plan: required with two or more Plans"},
		{"  default_plan: free\n", "  default_plan: gold\n", "spec.default_plan: unknown local key gold"},
		{"      models:\n        - fast\n      storages:\n        - document_templates\n", "      models:\n        - turbo\n", "spec.agents.form.models: unknown local key turbo"},
		{"      models:\n        - fast\n      storages:\n        - document_templates\n", "      models: []\n", "spec.agents.form.models: expected 1 to 100 items"},
		{"      default_model: fast\n      storages: []\n", "      default_model: turbo\n", "spec.agents.text.default_model: unknown local key turbo"},
		{"        - document_templates\n        - product_documentation\n", "        - document_templates\n        - document_templates\n", "spec.agents.main.storages: duplicate document_templates"},
		{"            allowed:\n              - fast\n", "            allowed: []\n", "spec.plans.plus.agents.main.models.allowed: expected 1 to 100 items"},
		{"        main:\n          input: false\n", "        form:\n          models: {allowed: [smart]}\n", "spec.plans.free.agents.form.models.allowed: unknown local key smart"},
		{"        main:\n          input: false\n", "        main:\n          input: 0\n", "spec.plans.free.agents.main.input: expected boolean"},
		{"        - main\n", "        - ghost\n", "spec.quotas.messages.agents: unknown local key ghost"},
		{"forms: 10", "forms: -1", "spec.plans.free.limits.forms"},
		{"period: 1m", "period: 31d", "spec.quotas.forms.period"},
		{"period: 1m", "period: 1w", "spec.quotas.forms.period"},
		{"    pro:\n", "    pro:\n      archived: true\n", "spec.plans.pro: invalid or unknown fields"},
		{"    - model: economy_model\n      as: fast\n", "    - model: economy_model\n      as: fast\n      default: true\n", "spec.models.fast: invalid or unknown fields"},
		{"      as: form", "      as: Form", "spec.agents[0].as"},
		{"      memory: read_write\n", "      memory: write\n", "spec.agents.main.memory: expected none, read or read_write"},
		{"          memory: read\n", "          memory: true\n", "spec.plans.plus.agents.main.memory: expected none, read or read_write"},
		{"  models:\n    - model: economy_model\n      as: fast\n    - model: reasoning_model\n      as: smart\n  default_model: fast\n", "  models: []\n", "spec.agents.form.models: unknown local key fast"},
		{"  models:\n    - model: economy_model\n      as: fast\n    - model: reasoning_model\n      as: smart\n  default_model: fast\n  agents:\n    - agent: form_assistant\n      as: form\n      models:\n        - fast\n", "  models: []\n  agents:\n    - agent: form_assistant\n      as: form\n", "spec.agents.form: requires at least one App Model"},
	} {
		if !strings.Contains(paperdeskYAML, tc.old) {
			t.Fatalf("fixture lacks %q", tc.old)
		}
		writeFiles(t, root, map[string]string{"apps/paperdesk.yaml": strings.Replace(paperdeskYAML, tc.old, tc.new, 1)})
		_, err := load(root, nil, false)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%q: want %q, got %v", tc.new, tc.want, err)
		}
	}
}

func TestPreviousAgentAndAppFormatsFailClearly(t *testing.T) {
	for _, tc := range []struct {
		files map[string]string
		want  string
	}{
		{map[string]string{"apps/product.yaml": strings.Replace(appYAML, "agents: []", "agents: [{name: main}]", 1)}, "spec.agents[0].agent"},
		{map[string]string{"agents/support/agent.yaml": "version: 1\nkind: agent\nslug: support\nspec:\n  name: Support\n  models: [smart]\n  tools: []\n", "agents/support/instruction.md": "Help\n"}, "spec.models is unsupported"},
		{map[string]string{"agents/support/agent.yaml": "version: 1\nkind: agent\nslug: support\nspec:\n  name: Support\n  tools: []\n", "agents/support/instruction.md": "Help\n", "agents/support/policies/member.yaml": "version: 1\nkind: policy\nname: member\nspec: {}\n"}, "agents/support/policies: Agent Policies are unsupported"},
	} {
		root := t.TempDir()
		writeFiles(t, root, tc.files)
		if _, err := load(root, nil, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %q, got %v", tc.want, err)
		}
	}
}

func TestAppToolEndpointRoundTripsWithoutEnvURL(t *testing.T) {
	value := appYAML + "  tool_endpoint:\n    url: https://provider.example/tools\n"
	env := appYAML + "  tool_endpoint:\n    var: TOOLS_URL\n"
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/product.yaml": value})
	g, err := load(root, nil, false)
	if err != nil || wire(obj(g.Apps[0]["spec"])["tool_endpoint"]) != `{"url":"https://provider.example/tools","url_source":"value"}` {
		t.Fatal("value endpoint", err, wire(g))
	}
	files, err := render(g, nil)
	if err != nil || files["apps/product.yaml"] != value {
		t.Fatal("value endpoint did not round-trip", err, files["apps/product.yaml"])
	}

	writeFiles(t, root, map[string]string{"apps/product.yaml": env})
	g, err = load(root, map[string]string{"TOOLS_URL": "https://private.example/tools"}, false)
	if err != nil || wire(obj(g.Apps[0]["spec"])["tool_endpoint"]) != `{"url":"https://private.example/tools","url_source":"env"}` {
		t.Fatal("env endpoint not resolved", err, wire(g))
	}
	// Without the variable the API keeps the saved URL of the same App.
	g, err = load(root, nil, false)
	if err != nil || wire(obj(g.Apps[0]["spec"])["tool_endpoint"]) != `{"url_source":"env"}` {
		t.Fatal("absent env endpoint", err, wire(g))
	}
	inv, err := inspect(root)
	if err != nil {
		t.Fatal(err)
	}
	files, err = render(g, inv.locators)
	if err != nil || files["apps/product.yaml"] != env {
		t.Fatal("local locator not preserved", err, files["apps/product.yaml"])
	}
	files, err = render(g, nil)
	if err != nil || files["apps/product.yaml"] != strings.Replace(env, "TOOLS_URL", "AIMOUNT_APP_7_PRODUCT_13_TOOL_ENDPOINT_URL", 1) {
		t.Fatal("derived locator", err, files["apps/product.yaml"])
	}
	if _, err := load(root, map[string]string{"TOOLS_URL": "http://private.example/tools"}, false); err == nil || strings.Contains(err.Error(), "private.example") {
		t.Fatal("invalid env endpoint accepted or disclosed", err)
	}

	for _, endpoint := range []string{
		"{url: https://provider.example/tools, var: TOOLS_URL}",
		"{}",
		"{url: http://provider.example/tools}",
		"{url: 'https://provider.example/tools?q=1'}",
		"{var: 1_TOOLS}",
		"{url: https://provider.example/tools, url_source: value}",
		"{value: https://provider.example/tools}",
	} {
		writeFiles(t, root, map[string]string{"apps/product.yaml": appYAML + "  tool_endpoint: " + endpoint + "\n"})
		if _, err := load(root, nil, false); err == nil || !strings.Contains(err.Error(), "spec.tool_endpoint") {
			t.Errorf("invalid tool_endpoint %s: %v", endpoint, err)
		}
	}
}

func TestServerToolContractHasNoDestinationOrCredential(t *testing.T) {
	contract := "version: 1\nkind: tool_contract\nname: v1\nspec:\n  description: Lookup\n  type: server_webhook\n  input_schema:\n    type: object\n    additionalProperties: false\n  output_schema: {}\n"
	files := map[string]string{"tools/lookup/tool.yaml": "version: 1\nkind: tool\nslug: lookup\nspec:\n  name: Lookup\n  current_contract: v1\n"}
	root := t.TempDir()
	for webhook, want := range map[string]string{
		"": `{"timeout_seconds":10}`,
		"  webhook: {timeout_seconds: 5, invocation_name: lookup_v1}\n": `{"invocation_name":"lookup_v1","timeout_seconds":5}`,
	} {
		files["tools/lookup/contracts/v1.yaml"] = contract + webhook
		writeFiles(t, root, files)
		g, err := load(root, nil, false)
		if err != nil || wire(obj(objects(obj(g.Tools[0]["spec"])["contracts"])[0])["webhook"]) != want {
			t.Fatal("server webhook settings", err, wire(g))
		}
		rendered, err := render(g, nil)
		if err != nil {
			t.Fatal(err)
		}
		other := t.TempDir()
		writeFiles(t, other, rendered)
		if again, err := load(other, nil, false); err != nil || wire(again) != wire(g) {
			t.Fatal("server Contract did not round-trip", err, rendered)
		}
	}
	for _, webhook := range []string{
		"{url: {value: https://provider.example/tools}, auth: {none: {}}}",
		"{timeout_seconds: 31}",
		"null",
	} {
		files["tools/lookup/contracts/v1.yaml"] = contract + "  webhook: " + webhook + "\n"
		writeFiles(t, root, files)
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("old or invalid webhook field accepted: %s", webhook)
		}
	}
}

func TestAgentToolReferencesRoundTripWithSlugs(t *testing.T) {
	const agent = "version: 1\nkind: agent\nslug: support\nspec:\n  name: Support Assistant\n  tools:\n    - lookup\n    - slug: documents\n      contract: v1\n"
	const path = "agents/support/agent.yaml"
	root := t.TempDir()
	writeFiles(t, root, map[string]string{path: agent, "agents/support/instruction.md": "Help\n"})
	g, err := load(root, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"archived":false,"slug":"support","spec":{"instruction":"Help\n","name":"Support Assistant","tools":[{"slug":"lookup"},{"contract":"v1","slug":"documents"}]}}`; len(g.Agents) != 1 || wire(g.Agents[0]) != want {
		t.Fatal("unexpected Agent wire shape", wire(g.Agents))
	}
	files, err := render(g, nil)
	if err != nil || files[path] != agent {
		t.Fatal("Agent YAML changed shape", err, files[path])
	}
	for _, field := range []struct{ from, to string }{
		{"slug: support", "name: support"},
		{"name: Support Assistant", "display_name: Support Assistant"},
		{"slug: documents", "name: documents"},
	} {
		writeFiles(t, root, map[string]string{path: strings.Replace(agent, field.from, field.to, 1)})
		if _, err := load(root, nil, false); err == nil {
			t.Errorf("accepted retired field %q", field.to)
		}
	}
}
