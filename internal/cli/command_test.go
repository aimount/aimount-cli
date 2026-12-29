package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testProjectOwner = `"organization_id":"org_0123456789ABCDEF","organization":{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"},`

func TestOfflineCommandHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("not JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "Available Commands:"},
		{[]string{"-h"}, "Available Commands:"},
		{[]string{"--help"}, "Available Commands:"},
		{[]string{"auth"}, "login"},
		{[]string{"auth", "-h"}, "logout"},
		{[]string{"auth", "login", "--help"}, "aimount auth login"},
		{[]string{"project"}, "list"},
		{[]string{"help", "auth"}, "login"},
		{[]string{"apply", "--help"}, "--yes"},
		{[]string{"completion", "--help"}, "zsh"},
		{[]string{"app"}, "info"},
		{[]string{"app", "info", "--help"}, "info [org/app | id:app_…]"},
		{[]string{"status", "--help"}, "aimount status"},
		{[]string{"apply", "--help"}, "--require-empty"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			exit := Main(context.Background(), tc.args, map[string]string{"AIMOUNT_API_URL": "", "AIMOUNT_ACCESS_TOKEN": ""}, os.Stdin, &out, &stderr)
			if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "Usage:") || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
			}
		})
	}
}

func TestHelpAndParseErrorsUseOneJSONEnvelope(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"auth", "--help", "--json"}, true},
		{[]string{"help", "apply", "--json"}, true},
		{[]string{"plan", "--unsupported", "--json"}, false},
		{[]string{"plan", "--unsupported=synthetic-private", "--json=1"}, false},
		{[]string{"--json=false", "--invalid", "--json=True", "--", "--json=0"}, false},
		{[]string{"--https://synthetic-private@example.test", "--json"}, false},
		{[]string{"auth", "synthetic-private", "--json"}, false},
		{[]string{"app", "info", "synthetic-private", "--json"}, false},
	} {
		var out, stderr bytes.Buffer
		exit := Main(context.Background(), tc.args, nil, os.Stdin, &out, &stderr)
		var envelope object
		if json.Unmarshal(out.Bytes(), &envelope) != nil || envelope["version"] != float64(1) || envelope["ok"] != tc.ok || stderr.Len() != 0 || (exit == 0) != tc.ok {
			t.Fatalf("args=%v exit=%d stdout=%s stderr=%s", tc.args, exit, &out, &stderr)
		}
		if strings.Contains(out.String(), "synthetic-private") {
			t.Fatal("invalid argument disclosed")
		}
	}
}

func TestCobraFlagCompatibility(t *testing.T) {
	o, err := parseOptions([]string{"--dir", ".", "--api-url=https://API.example:443", "--json", "status"}, nil, true)
	if err != nil || o.Command != "status" || o.API != "https://api.example" || !o.NonInteractive {
		t.Fatal(o, err)
	}
	for _, args := range [][]string{
		{"plan", "--dir", "a", "--dir", "b"},
		{"--api-url", "https://example.test", "status", "--api-url=https://example.test"},
		{"plan", "--dir="},
		{"plan", "--api-url", ""},
		{"auth", "login", "--application-credentials"},
		{"status", "--prune"},
		{"status", "--prune=false"},
		{"--force=false", "plan"},
		{"plan", "--prune"},
		{"apply", "--force"},
		{"status", "extra"},
		{"plan", "--dir", "--project"},
		{"plan", "--require-empty"},
		{"apply", "--require-empty", "--prune"},
		{"apply", "--stack"},
		{"status", "--stack"},
		{"app", "info", "--app", "id:app_0123456789ABCDEF", "acme/store"},
		{"app", "info", "first", "second"},
	} {
		if _, err := parseOptions(args, nil, false); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCredentialNameArguments(t *testing.T) {
	for _, group := range []string{"api-key", "webhook-secret"} {
		for _, args := range [][]string{
			{"create", "shop", "-o", "value"},
			{"create", "shop", "-o", "value", "--name", " invalid"},
			{"create", "shop", "-o", "value", "--name", "one", "--name", "two"},
			{"create", "shop", "--name", "one"},
			{"list", "shop", "--name", "one"},
			{"list"},
			{"rotate", "shop"},
			{"revoke", "shop"},
			{"revoke", "shop", "--name", "backend"},
			{"revoke", "shop", "0000000000000001", "--name", "one"},
			{"revoke", "shop", "--id", "0000000000000001"},
		} {
			if _, err := parseOptions(append([]string{"app", group}, args...), nil, false); err == nil {
				t.Errorf("%s accepted %v", group, args)
			}
		}
		for _, args := range [][]string{{"create", "acme/shop"}, {"revoke", "acme/shop"}, {"list", "id:app_0000000000000001"}, {"create", "acme/shop", "-o", "new", "--name", "Мой backend"}} {
			if _, err := parseOptions(append([]string{"app", group}, args...), nil, true); err != nil {
				t.Errorf("refused %s %v: %v", group, args, err)
			}
		}
	}
	for _, args := range [][]string{{"app", "connect", "shop"}, {"app", "api-key", "create", "shop", "--name", "Backend"}} {
		if _, err := parseOptions(args, map[string]string{"CI": "true"}, true); err == nil {
			t.Error("CI permitted missing --out")
		}
	}
}

func TestScopedFlagsKeepInterspersedPlacement(t *testing.T) {
	for _, args := range [][]string{
		{"apply", "--prune"},
		{"--yes", "apply", "--prune"},
		{"--yes", "pull"},
		{"--yes", "link"},
	} {
		if o, err := parseOptions(args, nil, false); err != nil || !(o.Prune || o.Yes) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestSafeCommandSuggestions(t *testing.T) {
	var out, stderr bytes.Buffer
	code := Main(context.Background(), []string{"aplpy"}, nil, os.Stdin, &out, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "apply") || strings.Contains(stderr.String(), "aplpy") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
}

func TestUnknownRootCommandKeepsValidationCode(t *testing.T) {
	var out, stderr bytes.Buffer
	code := Main(context.Background(), []string{"unknown", "--json"}, nil, os.Stdin, &out, &stderr)
	var envelope object
	if json.Unmarshal(out.Bytes(), &envelope) != nil || code != 1 || obj(envelope["error"])["code"] != "validation_failed" || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
}

func TestNextCommandRetainsExplicitStackDirectory(t *testing.T) {
	o, err := parseOptions([]string{"link", "--project", "acme/store", "-d", "/tmp/operator's stack", "--api-url", "https://api.example.test"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	o.Root = t.TempDir()
	var out bytes.Buffer
	printText(&out, Result{Command: "link", Value: object{"project": object{"slug": "store", "organization": object{"slug": "acme"}, "id": "prj_0123456789ABCDEF"}}}, o)
	if !strings.Contains(out.String(), `aimount pull --project acme/store --api-url 'https://api.example.test' --dir '/tmp/operator'\''s stack'`) {
		t.Errorf("lost target in pull hint: %s", &out)
	}
}

func TestAllHumanSummaries(t *testing.T) {
	target := object{"api": "https://api.example.test", "project": object{"id": "prj_0123456789ABCDEF", "name": "Pet Care"}}
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{Result{Command: "auth login", Value: object{"identity": object{"principal": object{"user_id": "usr_0123456789ABCDEF"}}}}, "Signed in"},
		{Result{Command: "auth logout", Value: object{"api": "https://api.example.test", "revocation": "revoked"}}, "Saved CLI session revoked and removed"},
		{Result{Command: "auth logout", Value: object{"api": "https://api.example.test", "revocation": "missing"}}, "No saved CLI session"},
		{Result{Command: "link", Value: target}, "Project linked"},
		{Result{Command: "status", Value: object{"api": "https://api.example.test"}}, "Not linked"},
		{Result{Command: "project list", Value: object{"items": []any{}}}, "No active Projects"},
		{Result{Command: "pull", Value: object{"files": []string{"tools/pets/tool.yaml"}}}, "Pulled 1 managed files"},
		{Result{Command: "apply", Value: object{"target": target, "changed": true, "resources": []any{object{"operation": "CREATE", "kind": "tool", "id": "tol_0123456789ABCDEF"}}}}, "Stack applied"},
		{Result{Command: "apply", Value: object{"target": target, "changed": false}}, "No changes. Your Stack is up to date."},
		{Result{Command: "plan", API: str(target["api"]), Project: obj(target["project"]), Value: object{"target": target, "plan": object{"changes": []any{}}}}, "Pet Care"},
	} {
		var out bytes.Buffer
		printText(&out, tc.result, Options{Command: tc.result.Command})
		if !strings.Contains(out.String(), tc.want) || strings.HasPrefix(out.String(), "{") {
			t.Errorf("%s: %s", tc.result.Command, &out)
		}
	}
	if got := textValue("line\n\x1b[31m\u009b\t"); got != "line\\u000a\\u001b[31m\\u009b\\u0009" {
		t.Fatalf("unsafe text: %q", got)
	}
}

func TestTextErrorsAreReadableAndSafe(t *testing.T) {
	for _, args := range [][]string{
		{"status", "--unsupported"},
		{"plan", "--", "--json"},
		{"--json", "--json=false", "--invalid"},
		{"--json", "--invalid=synthetic-private", "--json=0"},
	} {
		var out, stderr bytes.Buffer
		exit := Main(t.Context(), args, nil, os.Stdin, &out, &stderr)
		if exit != 1 || out.Len() != 0 || !strings.HasPrefix(stderr.String(), "Error: ") || strings.Contains(stderr.String(), "synthetic-private") {
			t.Errorf("args=%q exit=%d stdout=%s stderr=%s", args, exit, &out, &stderr)
		}
	}
}

func TestCompletionIsOffline(t *testing.T) {
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), []string{"completion", "zsh"}, map[string]string{"AIMOUNT_API_URL": ""}, os.Stdin, &out, &stderr)
	if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "#compdef aimount") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
	}
}

func TestCompletionProtocolKeepsDirectiveLast(t *testing.T) {
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), []string{"__complete", "auth", ""}, nil, os.Stdin, &out, &stderr)
	if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "login\t") || !strings.HasSuffix(out.String(), ":4\n") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
	}
}

func TestCompletionShorthands(t *testing.T) {
	// Cobra also sends completion errors directly to stderr and its debug file.
	debug := filepath.Join(t.TempDir(), "completion-debug")
	t.Setenv("BASH_COMP_DEBUG_FILE", debug)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"plan", "-d", ""}, ":0\n"},
		{[]string{"plan", "-dstack", ""}, ":0\n"},
		{[]string{"app", "connect", "store", "-o", ""}, ":0\n"},
		{[]string{"app", "connect", "store", "-o.env", ""}, ":0\n"},
		{[]string{"apply", "-y", ""}, ":0\n"},
		{[]string{"apply", "-ydstack", ""}, ":0\n"},
		{[]string{"plan", "-o", ""}, ":1\n"},
		{[]string{"plan", "-osynthetic-private", ""}, ":1\n"},
		{[]string{"plan", "-dstack", "-dsynthetic-private", ""}, ":1\n"},
		{[]string{"plan", "-synthetic-private", ""}, ":1\n"},
	} {
		var out, stderr bytes.Buffer
		exit := Main(t.Context(), append([]string{"__complete"}, tc.args...), nil, os.Stdin, &out, &stderr)
		if exit != 0 || stderr.Len() != 0 || out.String() != tc.want {
			t.Errorf("args=%q exit=%d stdout=%q stderr=%q", tc.args, exit, &out, &stderr)
		}
	}
	if data, err := os.ReadFile(debug); err == nil && len(data) != 0 {
		t.Error("unexpected Cobra completion diagnostics")
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestResolveAppOutput(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const projectID = "prj_0123456789ABCDEF"
	const appID = "app_0123456789ABCDEF"
	const otherID = "app_0000000000000001"
	const goodBindings = `{"version":1,"bindings":[{"kind":"model","slug":"product","id":"mdl_0123456789ABCDEF"},{"kind":"app","slug":"other","id":"` + otherID + `"},{"kind":"app","slug":"product","id":"` + appID + `"},{"kind":"app","slug":"old_product","id":"` + appID + `","future":true}]}`
	root := t.TempDir()

	for _, tc := range []struct {
		name, slug, body, wantID, wantError string
		status                              int
		text, linked                        bool
	}{
		{name: "primary text via linked project", slug: "product", body: goodBindings, wantID: appID, text: true, linked: true},
		{name: "alias JSON via explicit project", slug: "old_product", body: goodBindings, wantID: appID},
		{name: "second App resolves independently", slug: "other", body: goodBindings, wantID: otherID},
		{name: "no prefix match", slug: "prod", body: goodBindings, wantError: "app_not_found"},
		{name: "empty bindings", slug: "product", body: `{"version":1,"bindings":[]}`, wantError: "app_not_found"},
		{name: "duplicate binding even with same ID", slug: "product", body: `{"version":1,"bindings":[{"kind":"app","slug":"product","id":"` + appID + `"},{"kind":"app","slug":"product","id":"` + appID + `"}]}`, wantError: "invalid_response"},
		{name: "opaque App ID", slug: "product", body: `{"version":1,"bindings":[{"kind":"app","slug":"product","id":"opaque"}]}`, wantError: "invalid_response"},
		{name: "wrong App ID prefix", slug: "product", body: strings.ReplaceAll(goodBindings, appID, "prj_0123456789ABCDEF"), wantError: "invalid_response"},
		{name: "malformed bindings", slug: "product", body: `{"version":1,"bindings":null}`, wantError: "invalid_response"},
		{name: "API not found", slug: "product", body: `{"error":{"code":"not_found"}}`, status: 404, wantError: "not_found"},
		{name: "API permission failure", slug: "product", body: `{"error":{"code":"permission_denied"}}`, status: 403, wantError: "permission_denied"},
		{name: "transport failure", slug: "product", status: -1, wantError: "transport_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case "GET /v0/projects/" + projectID:
					io.WriteString(w, `{"id":"`+projectID+`","slug":"example_project","name":"Example",`+testProjectOwner+`"status":"active"}`)
				case "GET /v0/projects/" + projectID + "/stack/bindings":
					if tc.status == -1 {
						panic(http.ErrAbortHandler)
					}
					if tc.status > 0 {
						w.WriteHeader(tc.status)
					}
					io.WriteString(w, tc.body)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			writeFiles(t, root, map[string]string{".aimount/project.json": wire(object{"project_id": projectID, "api_url": server.URL})})
			args := []string{"app", "info", "--dir", root, tc.slug, "--api-url", server.URL}
			if !tc.linked {
				args = append(args, "--project", "id:"+projectID)
			}
			if !tc.text {
				args = append(args, "--json")
			}
			var out, stderr bytes.Buffer
			exit := Main(context.Background(), args, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr)
			if stderr.Len() != 0 {
				t.Fatalf("unexpected stderr %q", &stderr)
			}
			if tc.text {
				if exit != 0 || !strings.Contains(out.String(), tc.wantID) {
					t.Fatalf("exit=%d stdout=%q", exit, &out)
				}
				return
			}
			var envelope object
			if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || envelope["version"] != float64(1) || envelope["command"] != "app info" {
				t.Fatalf("unexpected envelope %q: %v", &out, err)
			}
			if tc.wantError == "" {
				if exit != 0 || envelope["ok"] != true || obj(envelope["result"])["app_id"] != tc.wantID {
					t.Fatalf("exit=%d stdout=%q", exit, &out)
				}
			} else if exit != 1 || envelope["ok"] != false || obj(envelope["error"])["code"] != tc.wantError {
				t.Fatalf("exit=%d stdout=%q want error %s", exit, &out, tc.wantError)
			}
		})
	}
}

func TestLinkProjectChoices(t *testing.T) {
	const org = "org_0123456789ABCDEF"
	const id = "prj_0123456789ABCDEF"
	const project = `{"id":"` + id + `","slug":"store","name":"My Store\n\u001b",` + testProjectOwner + `"status":"active"}`
	for _, tc := range []struct {
		name, grant, items, input, wantError string
		create                               bool
	}{
		{"token without grant", "", project, "y\n", "", false},
		{"confirm with grant", `,"project_create":true`, project, "y\n", "", false},
		{"decline", `,"project_create":true`, project, "n\n", "cancelled", false},
		{"empty without grant", "", "", "1\n", "project_create_required", false},
		{"first declined", `,"project_create":true`, "", "n\n", "cancelled", true},
		{"first EOF", `,"project_create":true`, "", "", "cancelled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "GET /v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"`+tc.grant+`}}`)
				case "GET /v0/organizations":
					io.WriteString(w, `{"items":[{"id":"`+org+`","slug":"acme","name":"Acme","role":"owner"}],"next_cursor":null}`)
				case "GET /v0/projects":
					io.WriteString(w, `{"items":[`+tc.items+`],"next_cursor":null}`)
				case "GET /v0/projects/" + id:
					io.WriteString(w, project)
				default:
					t.Error("unexpected request", req.Method, req.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			var stderr bytes.Buffer
			r := runner{ctx: t.Context(), in: strings.NewReader(tc.input), errOut: &stderr, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}}
			result, err := r.run(Options{Command: "link", Root: t.TempDir(), API: server.URL})
			if tc.wantError != "" {
				if ce, ok := err.(*CommandError); !ok || ce.Code != tc.wantError {
					t.Fatal("expected", tc.wantError, err)
				}
			} else if err != nil || obj(obj(result.Value)["project"])["id"] != id {
				t.Fatal("wrong selection", err, result)
			}
			prompt := stderr.String()
			if tc.items == "" {
				if strings.Contains(prompt, "Create your first Project? [Y/n]") != tc.create || strings.Contains(prompt, "Project name") || strings.Contains(prompt, "Create Project") {
					t.Fatalf("unexpected first Project prompt: %q", prompt)
				}
				return
			}
			if !strings.Contains(prompt, `My Store\u000a\u001b`) || strings.Contains(prompt, id) || strings.Contains(prompt, "\x1b") || strings.Contains(prompt, "Create Project") != tc.create || strings.Contains(prompt, `"new"`) {
				t.Fatalf("unexpected choices: %q", prompt)
			}
		})
	}
}

func TestProjectCreationBoundaries(t *testing.T) {
	const org = "org_0123456789ABCDEF"
	const id = "prj_0123456789ABCDEF"
	const created = `{"id":"` + id + `",` + testProjectOwner + `"slug":"store","name":"Store","status":"active","unknown":"private-field"}`
	for _, scenario := range []string{"create", "missing slug", "no grant", "unknown", "retry denied", "wrong org", "unknown selector", "link write failure"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root := t.TempDir()
			binding := filepath.Join(root, ".aimount", "project.json")
			const old = `{"api_url":"https://unused.invalid","project_id":"prj_0000000000000001"}`
			if scenario != "link write failure" {
				if err := os.MkdirAll(filepath.Dir(binding), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(binding, []byte(old), 0600); err != nil {
					t.Fatal(err)
				}
			}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v0/auth/identity":
					grant := `,"project_create":true`
					if scenario == "no grant" {
						grant = `,"app_credentials":true,"model_credentials":true`
					}
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"`+grant+`}}`)
				case "GET /v0/organizations":
					io.WriteString(w, `{"items":[{"id":"`+org+`","slug":"acme","name":"Acme","role":"owner"}],"next_cursor":null}`)
				case "GET /v0/resolve":
					if r.URL.RawQuery == "organization=acme&project=missing" {
						w.WriteHeader(404)
						io.WriteString(w, `{"error":{"code":"not_found"}}`)
						return
					}
					if r.URL.RawQuery != "organization=acme" {
						t.Error("unexpected resolution", r.URL.RawQuery)
					}
					io.WriteString(w, `{"organization":{"id":"`+org+`","slug":"acme","alias":false}}`)
				case "GET /v0/organizations/" + org:
					io.WriteString(w, `{"id":"`+org+`","slug":"acme","name":"Acme","role":"owner"}`)
				case "GET /v0/projects":
					io.WriteString(w, `{"items":[],"next_cursor":null}`)
				case "POST /v0/organizations/" + org + "/projects":
					writes++
					if scenario == "retry denied" && writes == 2 {
						w.WriteHeader(403)
						io.WriteString(w, `{"error":{"code":"permission_denied"}}`)
						return
					}
					if scenario == "unknown" || scenario == "retry denied" {
						w.WriteHeader(503)
						io.WriteString(w, `{"error":{"code":"service_unavailable"}}`)
						return
					}
					if scenario == "link write failure" {
						if err := os.WriteFile(filepath.Dir(binding), []byte("occupied"), 0600); err != nil {
							t.Error(err)
						}
					}
					w.WriteHeader(201)
					if scenario == "wrong org" {
						io.WriteString(w, strings.Replace(created, org, "org_0000000000000002", 1))
						return
					}
					io.WriteString(w, created)
				case "GET /v0/projects/" + id:
					io.WriteString(w, created)
				default:
					t.Error("unexpected request", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			dir, err := globalDirectory()
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "config.json")
			selected := "org_0000000000000002"
			if scenario == "link write failure" {
				selected = org
			}
			if err := atomicJSON(config, object{"contexts": object{server.URL: object{"user_id": "usr_0123456789ABCDEF", "organization_id": selected}}}); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(config)
			env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic", "AIMOUNT_API_URL": server.URL}
			var out, stderr bytes.Buffer
			if scenario == "retry denied" {
				r := runner{ctx: t.Context(), in: strings.NewReader("y\n"), errOut: &stderr, env: env}
				_, err := r.run(Options{Command: "project", Args: []string{"create"}, Root: root, API: server.URL, Organization: "acme", ProjectName: "Store", ProjectSlug: "store"})
				server.Close()
				ce, ok := err.(*CommandError)
				if !ok || ce.Code != "project_create_unknown" || writes != 2 || ce.Details["unknown"] != true {
					t.Fatal("retry denial lost original uncertainty", err, writes)
				}
				return
			}
			if scenario == "link write failure" {
				r := runner{ctx: t.Context(), in: strings.NewReader("y\nStore\nstore\n"), errOut: &stderr, env: env}
				_, err := r.run(Options{Command: "link", Root: root, API: server.URL})
				server.Close()
				if err == nil || writes != 1 || !strings.Contains(stderr.String(), "aimount link id:"+id) {
					t.Fatal("missing recovery after confirmed creation", err, stderr.String())
				}
				return
			}
			args := []string{"project", "create", "--org", "acme", "--json", "-d", root, "--name", "Store", "--slug", "store"}
			want, wantWrites := "", 1
			switch scenario {
			case "missing slug":
				args = args[:len(args)-2]
				want, wantWrites = "project_input_required", 0
			case "no grant":
				want, wantWrites = "project_create_required", 0
			case "unknown", "wrong org":
				want = "project_create_unknown"
			case "unknown selector":
				args = []string{"link", "--project", "acme/missing", "--json", "-d", root, "--api-url", server.URL}
				want, wantWrites = "project_not_found", 0
			}
			exit := Main(t.Context(), args, env, os.Stdin, &out, &stderr)
			server.Close()
			after, _ := os.ReadFile(config)
			saved, _ := os.ReadFile(binding)
			var result object
			if json.Unmarshal(out.Bytes(), &result) != nil || strings.Contains(out.String(), "private-field") || stderr.Len() != 0 || writes != wantWrites || !bytes.Equal(before, after) || string(saved) != old {
				t.Fatal("unsafe output, context or unexpected write", writes, out.String(), stderr.String())
			}
			if scenario == "unknown selector" && !strings.Contains(str(obj(result["error"])["message"]), "aimount project list --org acme") {
				t.Fatal("lookup guidance points to the wrong Organization")
			}
			if want == "" {
				if exit != 0 || obj(obj(result["result"])["project"])["id"] != id {
					t.Fatal(out.String())
				}
			} else if exit == 0 || obj(result["error"])["code"] != want {
				t.Fatal("wrong error", out.String())
			}
		})
	}
}

func TestStatusUsesProjectWithoutStackDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const projectID = "prj_0123456789ABCDEF"
	const projectOrg = "org_0123456789ABCDEF"
	const selectedOrg = "org_0000000000000001"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "GET /v0/projects/" + projectID:
			io.WriteString(w, `{"id":"`+projectID+`",`+testProjectOwner+`"slug":"playground","name":"Playground","status":"active"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "config.json"), object{"api_url": server.URL, "contexts": object{server.URL: object{"user_id": "usr_0123456789ABCDEF", "organization_id": selectedOrg}}}); err != nil {
		t.Fatal(err)
	}
	args := []string{"status", "--project", "id:" + projectID, "--dir", t.TempDir(), "--api-url", server.URL, "--json"}
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), args, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr)
	var envelope object
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || exit != 0 || stderr.Len() != 0 || envelope["ok"] != true {
		t.Fatalf("exit=%d stdout=%q stderr=%q: %v", exit, &out, &stderr, err)
	}
	result := obj(envelope["result"])
	if result["organization_id"] != nil || obj(result["project"])["organization_id"] != projectOrg {
		t.Fatal("wrong Organization identities", result)
	}
	out.Reset()
	if Main(t.Context(), args[:len(args)-1], map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr) != 0 ||
		!strings.Contains(out.String(), "Acme (acme)") || strings.Contains(out.String(), selectedOrg) || strings.Contains(out.String(), projectOrg) {
		t.Errorf("only owner label should be shown: %s %s", &out, &stderr)
	}
	for _, key := range []string{"project_organization_slug", "stack_empty"} {
		if _, present := result[key]; present {
			t.Fatalf("ordinary status returned %s: %v", key, result)
		}
	}
}

func TestHumanOutputFromCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/auth/identity":
			w.Write([]byte(`{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`))
		case "/v1/management/organizations":
			w.Write([]byte(`{"items":[{"id":"org_0123456789ABCDEF","slug":"demo_org","name":"Demo","role":"owner"}],"next_cursor":null}`))
		case "/v0/projects":
			w.Write([]byte(`{"items":[{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Pet Care\u001b[31m\nInjected",` + testProjectOwner + `"status":"active"}],"next_cursor":null}`))
		case "/v0/projects/prj_0123456789ABCDEF":
			w.Write([]byte(`{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Pet Care",` + testProjectOwner + `"status":"active"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic-private-token", "AIMOUNT_API_URL": server.URL}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"auth", "login", "--verbose"}, []string{"Manage App credentials", "AIMOUNT_ACCESS_TOKEN"}},
		{[]string{"status", "--verbose"}, []string{"Account", "usr_0123456789ABCDEF", "AIMOUNT_ACCESS_TOKEN"}},
		{[]string{"org", "list"}, []string{"ROLE", "Demo"}},
		{[]string{"project", "list"}, []string{"Acme", "example_project", "Pet Care\\u001b[31m\\u000aInjected"}},
		{[]string{"status", "--project", "id:prj_0123456789ABCDEF"}, []string{"API", "Project", "Pet Care"}},
		{[]string{"unlink", "--dir", t.TempDir()}, []string{"already unlinked"}},
	} {
		var out, stderr bytes.Buffer
		if code := Main(context.Background(), tc.args, env, os.Stdin, &out, &stderr); code != 0 {
			t.Fatalf("%v: exit=%d stderr=%s", tc.args, code, &stderr)
		}
		for _, want := range tc.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%v: missing %s in %s", tc.args, want, &out)
			}
		}
		if strings.HasPrefix(out.String(), "{") || strings.ContainsAny(out.String(), "\x1b\x9b") || strings.Contains(out.String(), "synthetic-private") {
			t.Fatalf("unreadable/unsafe output: %s", &out)
		}
	}
}
