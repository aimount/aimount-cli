package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNamedInputSafety(t *testing.T) {
	root := t.TempDir()
	second := strings.Replace(modelYAML, "slug: smart", "slug: fast", 1)
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, "models/fast.yaml": second})
	env := map[string]string{"OPENAI_TEST": "synthetic-only"}
	g, err := load(root, env, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire(g), "synthetic-only") || strings.Contains(wire(g), "OPENAI_TEST") {
		t.Fatal("value or local locator leaked before apply")
	}
	plan := object{"changes": []any{}}
	for _, slug := range []string{"smart", "fast"} {
		plan["changes"] = append(list(plan["changes"]), object{"kind": "model", "slug": slug, "credential_review": []any{object{"target": "primary", "action": "replace"}}})
	}
	needed, err := requiredInputs(g, plan, env)
	if err != nil || len(needed) != 2 || strings.Contains(wire(plan), "synthetic-only") {
		t.Fatal("required inputs", err)
	}
	var ce *CommandError
	if !errors.As(checkRequired(needed, nil, true), &ce) || len(list(ce.Details["inputs"])) != 2 {
		t.Fatal("missing targets not aggregated")
	}
	for _, value := range []string{"", " \t", "key\n", "\rkey", "key\x00", "key\x1b", "key\x7f", "\xff", strings.Repeat("a", 16385)} {
		if checkRequired(needed, map[string]string{"OPENAI_TEST": value}, false) == nil {
			t.Error("invalid provider key accepted")
		}
	}
	if err := (&runner{env: env}).fillSecrets(needed, Options{NonInteractive: true}, "operator-token"); err != nil || strings.Count(wire(g), "synthetic-only") != 2 {
		t.Fatal("approved targets not filled", err)
	}
	writeFiles(t, root, map[string]string{"models/fast.yaml": strings.Replace(second, "provider: openai", "provider: openai_compatible\n      api: responses\n      base_url: https://other.example.test", 1)})
	if _, err := load(root, env, false); err == nil || strings.Contains(err.Error(), "synthetic-only") {
		t.Fatal("cross-provider reference accepted or exposed")
	}
	writeFiles(t, root, map[string]string{"models/fast.yaml": second, "apps/store.yaml": appYAML + "  tool_endpoint: {var: OPENAI_TEST}\n"})
	if _, err := load(root, env, false); err == nil || !strings.Contains(err.Error(), "distinct variables") {
		t.Fatal("mixed input purposes not rejected")
	}
}

func TestRevokedKeyHintUsesResolvedTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, ".aimount/project.json": `{"project_id":"prj_0000000000000001"}`})
	const id = "prj_0000000000000002"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/" + id:
			io.WriteString(w, `{"id":"`+id+`","slug":"store","name":"Store","status":"active"}`)
		case "/v0/projects/" + id + "/stack/plan":
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"code":"validation_failed","details":{"fields":[{"code":"credential_revoked","path":"graph.models[0].spec.connections[0]"}]}}}`)
		default:
			t.Error("unexpected target", req.URL.Path)
		}
	}))
	defer s.Close()
	r := runner{ctx: t.Context(), errOut: io.Discard, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}}
	o, err := parseOptions([]string{"plan", "--project", "id:" + id, "--api-url", s.URL, "--dir", root}, r.env, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.run(o)
	want := "aimount model replace-key smart --connection primary --project id:" + id + " --api-url '" + s.URL + "' --dir '" + root + "'"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("lost target: %v", err)
	}
}

func TestPlanAndDeclinedApplyNeverTransmitKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, "apps/product.yaml": appYAML + "  tool_endpoint: {var: HOOK_URL}\n"})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/prj_0123456789ABCDEF":
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store","status":"active"}`)
		case "/v0/projects/prj_0123456789ABCDEF/stack/plan":
			data, _ := io.ReadAll(r.Body)
			if bytes.Contains(data, []byte("synthetic-only")) || bytes.Contains(data, []byte("credential_changes")) {
				t.Error("key transmitted to plan")
			}
			io.WriteString(w, `{"version":1,"read_set":`+validReadSetJSON+`,"missing_tool_endpoints":["product"],"changes":[{"kind":"model","slug":"smart","id":"mdl_0123456789ABCDEF","operation":"UPDATE","credential_review":[{"action":"replace","target":"primary","expected_version":0}]}]}`)
		default:
			t.Error("unexpected mutation or discovery")
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	// A provider variable can accidentally point at the operator's own PAT.
	r := runner{ctx: t.Context(), errOut: io.Discard, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic-only", "OPENAI_TEST": "synthetic-only"}}
	_, err := r.run(Options{Command: "apply", Root: root, Project: "id:prj_0123456789ABCDEF", API: s.URL, NonInteractive: true, Yes: true})
	var inputError *CommandError
	if !errors.As(err, &inputError) || inputError.Code != "invalid_secret" || strings.Contains(err.Error(), "synthetic-only") {
		t.Fatal("operator PAT must not become a provider credential")
	}
	for _, cmd := range []string{"plan", "apply"} {
		var output bytes.Buffer
		r := runner{ctx: t.Context(), in: strings.NewReader("\nn\n"), errOut: &output, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic", "OPENAI_TEST": "synthetic-only"}}
		result, err := r.run(Options{Command: cmd, Root: root, Project: "id:prj_0123456789ABCDEF", API: s.URL, Output: "text"})
		if strings.Contains(output.String()+wire(result.Value), "synthetic-only") {
			t.Fatal("secret exposed")
		}
		if cmd == "plan" {
			if err != nil || output.Len() != 0 || !strings.Contains(wire(result.Value), "OPENAI_TEST") {
				t.Fatal("non-prompting plan", err)
			}
			continue
		}
		var ce *CommandError
		if !errors.As(err, &ce) || ce.Code != "cancelled" || !strings.Contains(output.String(), "Enter to skip") || !strings.Contains(output.String(), "OPENAI_TEST") {
			t.Fatal("missing URL skip or confirmation", err)
		}
	}
}
