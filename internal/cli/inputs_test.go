package cli

import (
	"errors"
	"strings"
	"testing"
)

func TestNamedInputSafety(t *testing.T) {
	root := t.TempDir()
	modelYAML := assistantFiles()["models/smart.yaml"]
	second := strings.Replace(modelYAML, "slug: smart", "slug: fast", 1)
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, "models/fast.yaml": second})
	env := map[string]string{"OPENAI_TEST": "synthetic-only"}
	g, _, err := buildEnvironment(t.Context(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	inputs := bindStackInputs(g)
	needed := []stackInput{inputs["smart/primary"], inputs["fast/primary"]}
	var ce *CommandError
	if !errors.As(checkRequired(needed, nil, true), &ce) || len(list(ce.Details["inputs"])) != 2 {
		t.Fatal("missing targets not aggregated")
	}
	for _, value := range []string{"", " \t", "key\n", "\rkey", "key\x00", "key\x1b", "key\x7f", "\xff", strings.Repeat("a", 16385)} {
		if checkRequired(needed, map[string]string{"OPENAI_TEST": value}, false) == nil {
			t.Error("invalid provider key accepted")
		}
	}
	values, err := (&runner{env: env}).stackValues(needed, Options{NonInteractive: true}, "operator-token")
	if err != nil || strings.Count(wire(values), "synthetic-only") != 2 {
		t.Fatal("approved targets not filled", err)
	}
	writeFiles(t, root, map[string]string{"models/fast.yaml": strings.Replace(second, "provider: openai", "provider: custom\n      api: responses\n      base_url: https://other.example.test", 1)})
	if _, _, err := buildEnvironment(t.Context(), root, ""); err == nil || !strings.Contains(err.Error(), "distinct variables") {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"models/fast.yaml": second, "app.yaml": "tool_endpoint: {var: OPENAI_TEST}\n"})
	if _, _, err := buildEnvironment(t.Context(), root, ""); err == nil || !strings.Contains(err.Error(), "distinct variables") {
		t.Fatal(err)
	}
}
