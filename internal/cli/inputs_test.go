package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML, ".aimount/project.json": `{"api_url":"https://other.invalid","project_id":"prj_0000000000000001"}`})
	const id = "prj_0000000000000002"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/" + id:
			io.WriteString(w, `{"id":"`+id+`","slug":"store","name":"Store",`+testProjectOwner+`"status":"active"}`)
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
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store",`+testProjectOwner+`"status":"active"}`)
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

func TestWebhookPreviewBeforePromptAndFinalApproval(t *testing.T) {
	const url = "https://orders.example.test/tools"
	for _, tc := range []struct {
		name, input                   string
		supplied, nonInteractive, yes bool
		plans, prompts                int
	}{
		{"skip", "\ny\n", false, false, false, 1, 1},
		{"shared", url + "\ny\n", false, false, false, 2, 1},
		{"yes still asks", url + "\n", false, false, true, 2, 1},
		{"provided", "y\n", true, false, false, 1, 0},
		{"reused", "y\n", false, false, false, 1, 0},
		{"CI", "", false, true, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root := t.TempDir()
			app := appYAML + "  tool_endpoint: {var: HOOK_URL}\n"
			writeFiles(t, root, map[string]string{"apps/product.yaml": app, "apps/store.yaml": strings.Replace(app, "slug: product", "slug: store", 1)})
			plans, writes := 0, 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch r.URL.Path {
				case "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case "/v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store",`+testProjectOwner+`"status":"active"}`)
				case "/v0/projects/prj_0123456789ABCDEF/stack/plan":
					plans++
					missing := `,"missing_tool_endpoints":["product","store"]`
					readSet := validReadSetJSON
					if tc.name == "reused" {
						missing = ""
					}
					if plans > 1 || tc.supplied {
						if bytes.Count(body, []byte(url)) != 2 {
							t.Error("URL not applied to both Apps")
						}
						missing = ""
						readSet = strings.Replace(readSet, "original-etag", "latest-etag", 1)
					}
					io.WriteString(w, `{"version":1,"read_set":`+readSet+missing+`,"changes":[{"kind":"app","slug":"product","operation":"CREATE"}]}`)
				case "/v0/projects/prj_0123456789ABCDEF/stack/apply":
					writes++
					if bytes.Contains(body, []byte("latest-etag")) != (tc.supplied || tc.plans == 2) {
						t.Error("wrong approved read set")
					}
					io.WriteString(w, `{"version":1,"changed":true,"resources":[]}`)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			var out bytes.Buffer
			r := runner{ctx: t.Context(), in: strings.NewReader(tc.input), errOut: &out, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}}
			if tc.supplied {
				r.env["HOOK_URL"] = url
			}
			_, err := r.run(Options{Command: "apply", API: s.URL, Project: "id:prj_0123456789ABCDEF", Root: root, Output: "text", NonInteractive: tc.nonInteractive, Yes: tc.yes})
			s.Close()
			text := out.String()
			if err != nil || plans != tc.plans || writes != 1 || strings.Count(text, "Webhook URL for") != tc.prompts || strings.Count(text, "Organization") != 1 || strings.Contains(text, url) {
				t.Fatal(err, plans, writes, text)
			}
			if tc.prompts > 0 && (strings.Index(text, "Plan:") < 0 || strings.Index(text, "Plan:") > strings.Index(text, "Webhook URL for")) {
				t.Fatal("prompt before preview", text)
			}
			if !tc.yes && strings.LastIndex(text, "Plan:") > strings.Index(text, "Apply these changes?") {
				t.Fatal("approval before final plan", text)
			}
		})
	}
}

func TestApplyBlockedDeletionShowsConsequencesBeforeRefusal(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/product.yaml": appYAML})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/prj_0123456789ABCDEF":
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store",`+testProjectOwner+`"status":"active"}`)
		case "/v0/projects/prj_0123456789ABCDEF/stack/plan":
			io.WriteString(w, `{"version":1,"read_set":`+validReadSetJSON+`,"changes":[{"kind":"tool","slug":"lookup","operation":"DELETE","display_name":"Lookup","contract_type":"server_webhook","current_contract":"v1"}]}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	const bound = "https://staging.example.test"
	const id = "prj_0123456789ABCDEF"
	writeFiles(t, root, map[string]string{".aimount/project.json": wire(object{"api_url": bound, "project_id": id})})
	var out bytes.Buffer
	got := Main(t.Context(), []string{"apply", "--dir", root, "--project", "id:" + id, "--api-url", server.URL, "--yes"}, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &out)
	if got != 1 || strings.Count(out.String(), "Organization") != 1 || strings.Contains(out.String(), id) || strings.Contains(out.String(), "Apply these changes?") {
		t.Fatal(got, &out)
	}
	for _, want := range []string{bound, server.URL, "Target differs", "Delete Tool lookup: IRREVERSIBLE", "Webhook · v1", "aimount apply --prune --project acme/store"} {
		if !strings.Contains(out.String(), want) {
			t.Fatal("missing", want, &out)
		}
	}
	for _, command := range []string{"plan", "apply"} {
		empty := t.TempDir()
		writeFiles(t, empty, map[string]string{".aimount/project.json": wire(object{"api_url": bound, "project_id": id})})
		out.Reset()
		got := Main(t.Context(), []string{command, "--dir", empty, "--project", "id:" + id, "--api-url", server.URL}, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &out)
		if got != 1 || !strings.Contains(out.String(), "no resource definitions") || strings.Count(out.String(), "Organization") != 1 || !strings.Contains(out.String(), bound) || !strings.Contains(out.String(), server.URL) {
			t.Fatal(command, got, &out)
		}
	}
}
