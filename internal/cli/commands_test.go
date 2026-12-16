package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnsafeDirectoryHintIsNotCopyable(t *testing.T) {
	for _, dir := range []string{"my\tstack", "my\nstack", "my\xffstack"} {
		o, err := parseOptions([]string{"link", "store", "--dir", dir}, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		printText(&out, Result{Command: "link", Value: object{"project": object{"id": "prj_0123456789ABCDEF"}}}, o)
		if strings.Contains(out.String(), "aimount apply") || strings.Contains(out.String(), "aimount pull") || !strings.Contains(out.String(), "--dir") {
			t.Errorf("unsafe directory became a command: %q", out.String())
		}
	}
}

func TestProjectEnvironmentOnlyForProjectTargets(t *testing.T) {
	for _, project := range []string{"", "invalid/selector/extra"} {
		env := map[string]string{"AIMOUNT_PROJECT": project}
		for _, args := range [][]string{{"auth", "logout"}, {"auth", "login"}, {"org", "list"}, {"project", "list", "--org", "store"}} {
			if o, err := parseOptions(args, env, false); err != nil || o.Project != "" {
				t.Errorf("%v consumed an unrelated Project: %v", args, err)
			}
		}
		for _, cmd := range []string{"status", "link", "plan", "apply", "pull"} {
			if _, err := parseOptions([]string{cmd}, env, false); err == nil {
				t.Errorf("%s ignored invalid target", cmd)
			}
		}
	}
}

func TestInaccessibleOrganizationGuidance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const org = "org_0123456789ABCDEF"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/organizations/" + org + "/projects":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":"not_found"}}`)
		default:
			t.Error("unexpected fallback", req.URL.Path)
		}
	}))
	defer s.Close()
	r := runner{ctx: t.Context(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, errOut: io.Discard}
	o, err := parseOptions([]string{"project", "list", "--org", "id:" + org, "--dir", t.TempDir(), "--api-url", s.URL}, r.env, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.run(o)
	var api *APIError
	if !errors.As(err, &api) || api.Code != "not_found" || !strings.Contains(err.Error(), "aimount org list --api-url '"+s.URL+"'") || strings.Contains(err.Error(), "org switch") {
		t.Fatalf("lost error or endpoint: %v", err)
	}
}

func TestSavedLoginHintIgnoresAccountContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const user = "usr_0123456789ABCDEF"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v0/auth/identity" {
			t.Error("unexpected discovery request", req.URL.Path)
		}
		io.WriteString(w, `{"principal":{"user_id":"`+user+`"},"authentication":{"method":"pat","app_credentials":true,"model_credentials":true,"project_create":true}}`)
	}))
	defer s.Close()
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := updateAuth(filepath.Join(dir, "auth.json"), s.URL, "synthetic", false); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{user, "usr_0000000000000001"} {
		ctx := object{"user_id": account, "organization_id": "org_0123456789ABCDEF"}
		if err := atomicJSON(filepath.Join(dir, "config.json"), object{"contexts": object{s.URL: ctx}}); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		args := []string{"auth", "login", "--api-url", s.URL}
		if Main(t.Context(), args, nil, os.Stdin, &out, &stderr) != 0 {
			t.Fatal(&stderr)
		}
		if !strings.Contains(out.String(), "Next: aimount link --api-url '"+s.URL+"'") {
			t.Errorf("unexpected link guidance for %s: %s", account, &out)
		}
	}
}

func TestCommandsPlanApplyNoAutoRetryAndState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/smart.yaml": modelYAML})
	plans, writes := 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v0/auth/identity":
			w.Write([]byte(`{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`))
		case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
			w.Write([]byte(`{"id":"prj_0123456789ABCDEF","slug":"example_project",` + testProjectOwner + `"status":"active","name":"Synthetic"}`))
		case strings.HasSuffix(r.URL.Path, "/stack/bindings"):
			w.Write([]byte(`{"version":1,"bindings":[]}`))
		case strings.HasSuffix(r.URL.Path, "/stack/plan"):
			plans++
			w.Write([]byte(`{"version":1,"read_set":` + validReadSetJSON + `,"changes":[{"kind":"model","slug":"smart","operation":"CREATE"}]}`))
		case strings.HasSuffix(r.URL.Path, "/stack/apply"):
			writes++
			if !strings.HasPrefix(r.Header.Get("Idempotency-Key"), "s1.") {
				t.Error("bad key")
			}
			w.WriteHeader(503)
			w.Write([]byte(`{"error":{"code":"service_unavailable"}}`))
		case strings.HasSuffix(r.URL.Path, "/stack"):
			w.Write([]byte(`{"version":1,"models":[],"tools":[],"agents":[],"apps":[]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	base := []string{"--dir", root, "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL, "--json"}
	env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic-token", "OPENAI_TEST": "synthetic-key"}
	r := runner{ctx: context.Background(), in: strings.NewReader(""), errOut: &bytes.Buffer{}, env: env}
	pullOptions, e := parseOptions([]string{"pull", "--dir", t.TempDir(), "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
	if e != nil {
		t.Fatal(e)
	}
	empty, e := r.run(pullOptions)
	if e != nil || wire(obj(empty.Value)["files"]) != "[]" {
		t.Fatal("empty pull file list must remain a JSON array", e)
	}
	o, e := parseOptions(append([]string{"plan"}, base...), env, false)
	if e != nil {
		t.Fatal(e)
	}
	v, e := r.run(o)
	if e != nil || v.Command != "plan" {
		t.Fatal(v, e)
	}
	o, e = parseOptions(append([]string{"apply", "--yes"}, base...), env, false)
	if e != nil {
		t.Fatal(e)
	}
	_, e = r.run(o)
	a, ok := e.(*APIError)
	if !ok || !a.Unknown || writes != 1 || plans != 2 {
		t.Fatal(e, writes, plans)
	}
	o, e = parseOptions(append([]string{"link"}, base...), env, false)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = r.run(o); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(root, ".aimount/project.json"))
	if e != nil || !strings.Contains(string(b), "prj_0123456789ABCDEF") {
		t.Fatal(e)
	}
}

func TestBindingStaysInSelectedDirectory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "prj_0123456789ABCDEF"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/" + id:
			io.WriteString(w, `{"id":"`+id+`","name":"Demo","slug":"demo",`+testProjectOwner+`"status":"active"}`)
		default:
			t.Error("unexpected request", req.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	r := runner{ctx: t.Context(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "fixture"}, errOut: io.Discard}
	const binding = `{"project_id":"prj_0000000000000001"}`
	for _, command := range []string{"link", "unlink", "status"} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, map[string]string{"other/project.json": binding})
			if err := os.Symlink("other", filepath.Join(root, ".aimount")); err != nil {
				t.Fatal(err)
			}
			o := Options{Command: command, Root: root, API: server.URL, Yes: true}
			if command == "link" {
				o.Project = "id:" + id
			}
			_, err := r.run(o)
			data, readErr := os.ReadFile(filepath.Join(root, "other/project.json"))
			if err == nil || readErr != nil || string(data) != binding {
				t.Fatal("followed symlinked state directory", err, readErr)
			}
		})
	}
	t.Run("read-only ignore already covers binding", func(t *testing.T) {
		root := t.TempDir()
		ignore := filepath.Join(root, ".gitignore")
		if err := os.WriteFile(ignore, []byte(".aimount/\n"), 0400); err != nil {
			t.Fatal(err)
		}
		result, err := r.run(Options{Command: "link", Root: root, API: server.URL, Project: "id:" + id})
		if err != nil || len(result.Warnings) > 0 {
			t.Fatal("unnecessary write to .gitignore", result.Warnings, err)
		}
	})
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"notes": "keep"})
	if err := os.Symlink("notes", filepath.Join(root, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	result, err := r.run(Options{Command: "link", Root: root, API: server.URL, Project: "id:" + id})
	data, readErr := os.ReadFile(filepath.Join(root, "notes"))
	if err != nil || readErr != nil || len(result.Warnings) != 1 || string(data) != "keep" {
		t.Fatal("unsafe ignore maintenance", err, readErr)
	}
	for _, want := range []bool{true, false} {
		result, err = r.run(Options{Command: "unlink", Root: root})
		if err != nil || obj(result.Value)["unlinked"] != want {
			t.Fatal("wrong unlink outcome", result, err)
		}
	}
	if err := os.Symlink("../notes", filepath.Join(root, ".aimount/project.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = r.run(Options{Command: "unlink", Root: root}); err == nil || !strings.Contains(err.Error(), "aimount link") {
		t.Fatal("symlinked binding must be refused with recovery guidance", err)
	}
	if err := os.Remove(filepath.Join(root, ".aimount/project.json")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{".aimount/project.json": "not a binding"})
	if _, err = r.run(Options{Command: "unlink", Root: root}); err == nil || !strings.Contains(err.Error(), "aimount link") || !strings.Contains(err.Error(), "--dir '"+root+"'") || strings.Contains(err.Error(), "not a binding") {
		t.Fatal("malformed binding must be refused with safe recovery guidance", err)
	}
}

func TestLinkKeepsReviewedDirectory(t *testing.T) {
	root := t.TempDir()
	const old = `{"project_id":"prj_0000000000000001"}`
	writeFiles(t, root, map[string]string{".aimount/project.json": old})
	dir, err := openStackDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, err := updateBinding(t.Context(), dir, nil, object{"api_url": defaultAPI, "project_id": "prj_0123456789ABCDEF"}); err == nil {
		t.Fatal("overwrote a newly linked project without review")
	}
	if err := os.Rename(filepath.Join(root, ".aimount"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("moved", filepath.Join(root, ".aimount")); err != nil {
		t.Fatal(err)
	}
	if _, err := updateBinding(t.Context(), dir, object{"project_id": "prj_0000000000000001"}, object{"api_url": defaultAPI, "project_id": "prj_0123456789ABCDEF"}); err == nil {
		t.Fatal("followed state symlink after approval")
	}
	if data, err := os.ReadFile(filepath.Join(root, "moved/project.json")); err != nil || string(data) != old {
		t.Fatal("changed previous binding", err)
	}
}

func TestJSONDiagnosticCodes(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"models/a.yaml": "[", "models/b.yaml": "version: 1\nkind: model\n"})
	_, err := load(root, nil, false)
	var out bytes.Buffer
	if err == nil {
		t.Fatal("invalid inputs accepted")
	}
	printFailure(Options{Output: "json", Command: "plan"}, true, nil, err, &out, io.Discard)
	var result object
	if json.Unmarshal(out.Bytes(), &result) != nil || len(list(result["diagnostics"])) != 2 {
		t.Fatal(out.String())
	}
	want := map[string]string{"models/a.yaml": "invalid_syntax", "models/b.yaml": "invalid_schema"}
	for _, diag := range objects(result["diagnostics"]) {
		file := str(diag["file"])
		if want[file] == "" || diag["code"] != want[file] || diag["code"] != "invalid_"+str(diag["category"]) {
			t.Fatal("wrong diagnostic", diag)
		}
		delete(want, file)
	}
}

func TestPromptSignalCancellationIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	in, out := io.Pipe()
	defer in.Close()
	defer out.Close()
	r := runner{ctx: ctx, in: in, errOut: io.Discard}
	done := make(chan error, 1)
	go func() { _, e := r.ask("Confirm", Options{}); done <- e }()
	cancel()
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("cancel accepted")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("prompt ignores cancellation")
	}
}

func TestCompactPlanReview(t *testing.T) {
	plan := object{"changes": []any{
		object{"kind": "model", "slug": "default", "operation": "CREATE", "credential_review": []any{object{"target": "primary", "action": "replace", "expected_version": 0}}},
		object{"kind": "model", "slug": "existing", "operation": "ROTATE", "credential_review": []any{object{"target": "other", "action": "replace", "expected_version": 3}}},
		object{"kind": "agent", "slug": "new", "operation": "CREATE", "archived": true, "after": object{"instruction": "Initial text"}},
		object{"kind": "agent", "slug": "old", "operation": "ARCHIVE"},
		object{"kind": "app", "slug": "store", "operation": "RESTORE"},
	}, "required_secrets": []any{object{"var": "KEY", "source": "not provided", "model": "default", "connection": "primary", "provider": "openai", "origin": "https://api.openai.com"}}}
	out := semantic(plan, false)
	for _, want := range []string{"Models", "+ default", "Agents", "+ new [archived]", "~ old (archive)", "~ store (restore)",
		"existing/other (expected version 3)", "Plan: 2 to create, 0 to update, 0 to delete, 1 to archive, 1 to restore, 1 to rotate.",
		"Required secrets:\n  KEY (not provided) → default/primary [openai, https://api.openai.com]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	verbose := semantic(plan, true)
	for _, detail := range []string{"Initial text", "expected version 0"} {
		if strings.Contains(out, detail) || !strings.Contains(verbose, detail) {
			t.Errorf("wrong detail level for %q: %s vs %s", detail, out, verbose)
		}
	}
	var text bytes.Buffer
	printText(&text, Result{Command: "plan", Value: object{"plan": object{"changes": []any{}, "missing_tool_endpoints": []any{"store"}}}}, Options{})
	if !strings.Contains(text.String(), "No changes. Your Stack is up to date.") || !strings.Contains(text.String(), "Optional webhook not configured for store") || strings.Contains(text.String(), "Next:") {
		t.Error(text.String())
	}
}

func TestSemanticInstructionAndToolSet(t *testing.T) {
	plan := object{"changes": []any{object{"kind": "agent", "slug": "support", "operation": "UPDATE", "before": object{"instruction": "Old", "tools": []any{object{"slug": "lookup", "contract": "v1"}}}, "after": object{"instruction": "New\x1b", "tools": []any{object{"slug": "lookup", "contract": "v2"}}}}}}
	out := semantic(plan, false)
	if !strings.Contains(out, "Instructions changed") || strings.Contains(out, "--- saved") || strings.Contains(out, "New") {
		t.Fatal(out)
	}
	out = semantic(plan, true)
	for _, s := range []string{"lookup@v1", "lookup@v2", "--- saved\n+++ desired", "\\u001b"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %s", s)
		}
	}
	if strings.ContainsRune(out, '\x1b') {
		t.Fatal("terminal control")
	}
}

func TestExactSchemaPullRoundTrip(t *testing.T) {
	schema, e := parseYAML("const: 9007199254740993\nmultipleOf: 1e-400", "schema")
	if e != nil {
		t.Fatal(e)
	}
	g := emptyGraph()
	g.Tools = []object{{"slug": "lookup", "spec": object{"name": "Lookup", "enabled": true, "current_contract": "v1", "contracts": []any{object{"name": "v1", "description": "Lookup", "type": "client", "input_schema": object{"type": "object", "additionalProperties": false}, "output_schema": schema}}}}}
	files, e := render(g, nil)
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	writeFiles(t, root, files)
	loaded, e := load(root, nil, false)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(wire(loaded), "9007199254740993") || !strings.Contains(wire(loaded), "1e-400") {
		t.Fatal("precision lost")
	}
}

func TestPullLocatorAliasIdentityAndAmbiguity(t *testing.T) {
	g := emptyGraph()
	g.Models = []object{{"slug": "smart"}}
	bindings := []object{{"kind": "model", "slug": "old_smart", "id": "mdl_0000000000000001"}, {"kind": "model", "slug": "smart", "id": "mdl_0000000000000001"}}
	locs := map[string]string{"model/old_smart/primary/key": "MY_KEY"}
	out, e := pullLocators(g, locs, bindings)
	if e != nil || out["model/smart/primary/key"] != "MY_KEY" {
		t.Fatal(out, e)
	}
	if _, e = pullLocators(g, locs, append(bindings, bindings[0])); e == nil {
		t.Fatal("duplicate binding accepted")
	}
	g.Models = append(g.Models, object{"slug": "other"})
	if _, e = pullLocators(g, locs, append(bindings, object{"kind": "model", "slug": "other", "id": "mdl_0000000000000001"})); e == nil {
		t.Fatal("multiple exported parents accepted")
	}
	locator := pullLocator(nil)
	if locator("model", "a_b", "c", "key") == locator("model", "a", "b_c", "key") {
		t.Fatal("generated locator collision")
	}
}

func TestExportPlanToolsBelongToLocalAgent(t *testing.T) {
	g := emptyGraph()
	g.Tools = []object{{"slug": "lookup", "spec": object{}}, {"slug": "other", "spec": object{}}}
	g.Agents = []object{{"slug": "support", "spec": object{"tools": []any{object{"slug": "lookup"}}}}}
	rule := object{"tools": object{"allowed": []any{object{"slug": "lookup"}}}}
	g.Apps = []object{{"slug": "product", "spec": object{"models": object{}, "agents": object{"main": object{"agent": object{"slug": "support"}}}, "plans": object{"plus": object{"agents": object{"main": rule}}}}}}
	if e := validateExportGraph(g); e != nil {
		t.Fatal(e)
	}
	rule["tools"] = object{"allowed": []any{object{"slug": "other"}}}
	if e := validateExportGraph(g); e == nil || !strings.Contains(e.Error(), "Plan plus Tool other is not a Tool of local Agent main") {
		t.Fatal("Plan Tool outside the local Agent accepted", e)
	}
}

func TestActualPullPreservesLocatorsThroughAliasAndDetectsChangedBindings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	g := emptyGraph()
	g.Apps = []object{{"slug": "product", "archived": true, "spec": object{"name": "Product", "models": object{}, "agents": object{}, "tool_endpoint": object{"url_source": "env"}}}}
	local := emptyGraph()
	local.Apps = []object{maps.Clone(g.Apps[0])}
	local.Apps[0]["slug"] = "old_product"
	bindings := []any{object{"kind": "app", "slug": "product", "id": "app_0000000000000001"}, object{"kind": "app", "slug": "old_product", "id": "app_0000000000000001"}}
	for _, changed := range []bool{false, true} {
		root := t.TempDir()
		files, e := render(local, map[string]string{"app/old_product/tool_endpoint/url": "MY_URL"})
		if e != nil {
			t.Fatal(e)
		}
		writeFiles(t, root, files)
		writeFiles(t, root, map[string]string{"unknown.txt": "untouched"})
		reads := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v0/auth/identity":
				io.WriteString(w, `{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
			case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
				io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project",`+testProjectOwner+`"status":"active","name":"Safe"}`)
			case strings.HasSuffix(r.URL.Path, "/stack/bindings"):
				reads++
				bs := append([]any{}, bindings...)
				if changed && reads == 2 {
					bs[1] = object{"kind": "app", "slug": "old_product", "id": "app_0000000000000002"}
				}
				io.WriteString(w, wire(object{"version": 1, "bindings": bs}))
			case strings.HasSuffix(r.URL.Path, "/stack"):
				io.WriteString(w, wire(g))
			default:
				w.WriteHeader(404)
			}
		}))
		o, e := parseOptions([]string{"pull", "--yes", "--dir", root, "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL}, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, false)
		if e != nil {
			t.Fatal(e)
		}
		r := runner{ctx: context.Background(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, errOut: io.Discard}
		var preview bytes.Buffer
		r.errOut = &preview
		withoutForce := o
		withoutForce.Yes = false
		_, err := r.run(withoutForce)
		var refused *CommandError
		if !errors.As(err, &refused) || refused.Code != "confirmation_required" || reads != 1 || !strings.Contains(preview.String(), s.URL) || !strings.Contains(preview.String(), "Acme (acme)") {
			t.Fatalf("existing snapshot should require approval after preview: %v", err)
		}
		reads = 0
		_, e = r.run(o)
		s.Close()
		if changed {
			if e == nil {
				t.Fatal("changed bindings published")
			}
			for p, text := range files {
				b, _ := os.ReadFile(filepath.Join(root, p))
				if string(b) != text {
					t.Fatal("old root lost")
				}
			}
		} else {
			if e != nil {
				t.Fatal(e)
			}
			i, e := inspect(root)
			if e != nil || wire(i.locators) != `{"app/product/tool_endpoint/url":"MY_URL"}` {
				t.Fatal(i, e)
			}
			if _, e := os.Stat(filepath.Join(root, "apps/old_product.yaml")); !os.IsNotExist(e) {
				t.Fatal("renamed App file kept", e)
			}
		}
		b, e := os.ReadFile(filepath.Join(root, "unknown.txt"))
		if e != nil || string(b) != "untouched" {
			t.Fatal("unknown lost")
		}
	}
}

func TestPullUnsupportedGoRegexpPreservesOriginalRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, site := range []string{"pattern", "patternProperties"} {
		t.Run(site, func(t *testing.T) {
			root := t.TempDir()
			original := map[string]string{"models/old.yaml": modelYAML, "notes.txt": "unmanaged remains\n"}
			writeFiles(t, root, original)
			lock, err := publicationLock(root)
			if err != nil {
				t.Fatal(err)
			}
			lock.Close()
			before, err := snapshotPull(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			unsupported := object{"pattern": "(?=synthetic-private)"}
			if site == "patternProperties" {
				unsupported = object{"patternProperties": object{"(?=synthetic-private)": object{}}}
			}
			g := emptyGraph()
			g.Tools = []object{{"slug": "lookup", "spec": object{"name": "Lookup", "enabled": true, "current_contract": "v1", "contracts": []any{object{"name": "v1", "description": "Lookup", "type": "client", "input_schema": object{"type": "object", "additionalProperties": false}, "output_schema": unsupported}}}}}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project",`+testProjectOwner+`"status":"active","name":"Safe"}`)
				case strings.HasSuffix(r.URL.Path, "/stack/bindings"):
					io.WriteString(w, `{"version":1,"bindings":[]}`)
				case strings.HasSuffix(r.URL.Path, "/stack"):
					io.WriteString(w, wire(g))
				default:
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}
			o, err := parseOptions([]string{"pull", "--yes", "--dir", root, "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
			if err != nil {
				t.Fatal(err)
			}
			r := runner{ctx: context.Background(), env: env, errOut: io.Discard}
			_, err = r.run(o)
			if err == nil || !strings.Contains(err.Error(), "Go regexp") || strings.Contains(err.Error(), "synthetic-private") {
				t.Fatal("pull did not safely explain rejected regexp", err)
			}
			after, e := snapshotPull(context.Background(), root)
			if e != nil || !maps.Equal(before, after) {
				t.Fatal("failed pull changed original root", e)
			}
			for path, want := range original {
				got, e := os.ReadFile(filepath.Join(root, path))
				if e != nil || string(got) != want {
					t.Fatal("original file changed", e)
				}
			}
		})
	}
}

func TestActualPullPreservesSchemaScalarMeaning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	schema := object{"type": "object", "properties": object{"string": object{"const": "1e400"}, "1_000": object{"const": "-0x10"}, "large_hex": object{"const": json.Number("18446744073709551616")}, "numeric": object{"const": json.Number("9007199254740993")}, "1e400": object{"const": "null"}}}
	g := emptyGraph()
	g.Tools = []object{{"slug": "lookup", "spec": object{"name": "Lookup", "enabled": true, "current_contract": "v1", "contracts": []any{object{"name": "v1", "description": "Lookup", "type": "client", "input_schema": object{"type": "object", "additionalProperties": false}, "output_schema": schema}}}}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project",`+testProjectOwner+`"status":"active","name":"Safe"}`)
		case strings.HasSuffix(r.URL.Path, "/stack"):
			io.WriteString(w, wire(g))
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}
	o, e := parseOptions([]string{"pull", "--dir", root, "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
	if e != nil {
		t.Fatal(e)
	}
	r := runner{ctx: context.Background(), env: env, errOut: io.Discard}
	result, e := r.run(o)
	if e != nil {
		t.Fatal(e)
	}
	if wire(obj(result.Value)["files"]) != `["tools/lookup/contracts/v1.yaml","tools/lookup/tool.yaml"]` {
		t.Fatal("pull file list lost deterministic ordering")
	}
	loaded, e := load(root, nil, false)
	if e != nil {
		t.Fatal(e)
	}
	actual := objects(obj(loaded.Tools[0]["spec"])["contracts"])[0]["output_schema"]
	if wire(actual) != wire(schema) {
		t.Fatal("actual pull changed schema scalar meaning")
	}
}

func TestExportAppCompleteReferencesAndLifecycle(t *testing.T) {
	local := func(agent string) object { return object{"agent": object{"slug": agent}} }
	for _, tc := range []struct {
		name                                     string
		models, agents                           object
		local, agentArchived, appArchived, valid bool
	}{
		{"empty", object{}, object{}, false, false, false, true},
		{"server dependency is not local", object{}, object{"main": local("main")}, false, false, false, false},
		{"Model must be local", object{"fast": object{"model": object{"slug": "economy"}}}, object{}, true, false, false, false},
		{"export must use primary names", object{}, object{"main": local("old_main")}, true, false, false, false},
		{"one Agent under several keys", object{}, object{"main": local("main"), "form": local("main")}, true, false, false, true},
		{"active uses archived", object{}, object{"main": local("main")}, true, true, false, false},
		{"archived retains archived", object{}, object{"main": local("main")}, true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, map[string]string{"apps/product.yaml": appYAML})
			g, err := load(root, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			a := g.group("app")[0]
			a["archived"] = tc.appArchived
			obj(a["spec"])["models"] = tc.models
			obj(a["spec"])["agents"] = tc.agents
			if tc.local {
				g.Agents = []object{{"slug": "main", "archived": tc.agentArchived, "spec": object{"tools": []any{}}}}
			}
			err = validateExportGraph(g)
			if (err == nil) != tc.valid {
				t.Fatal("wrong complete App validation", err)
			}
		})
	}
}

func TestAppSemanticSetsAndAccurateErasureScope(t *testing.T) {
	ref := func(name string) object { return object{"slug": name} }
	before := object{
		"models": object{"fast": object{"model": ref("economy")}},
		"agents": object{"main": object{"agent": ref("main_assistant")}, "form": object{"agent": ref("form_assistant"), "models": []any{"fast"}}},
		"plans": object{
			"free": object{"agents": object{"main": object{"models": object{"allowed": []any{"fast"}}}}, "limits": []any{object{"agents": []any{"form"}, "requests": 2, "period": "1m"}, object{"agents": []any{"main"}, "requests": 1, "period": "1m"}}},
			"old":  object{},
		},
		"default_plan": "free",
	}
	after := object{
		"models":        object{"fast": object{"model": ref("economy")}, "smart": object{"model": ref("reasoning")}},
		"default_model": "fast",
		"agents":        object{"main": object{"agent": ref("main_assistant"), "storages": []any{ref("docs")}, "memory": "read"}, "form": object{"agent": ref("form_assistant"), "models": []any{"fast"}}},
		"plans": object{
			"free": object{"agents": object{"main": object{"models": object{"allowed": []any{"fast"}}}}, "limits": []any{object{"agents": []any{"form"}, "requests": 2, "period": "1m"}, object{"agents": []any{"main"}, "requests": 1, "period": "1m"}}},
		},
	}
	plan := object{"changes": []any{
		object{"kind": "app", "slug": "product", "operation": "DELETE", "runtime_cascade": true},
		object{"kind": "agent", "slug": "old", "operation": "DELETE", "erasure_scope": []any{"configuration"}},
		object{"kind": "app", "slug": "other", "operation": "UPDATE", "before": before, "after": after},
	}}
	out := semantic(plan, false)
	for _, want := range []string{
		"- old", "~ other", "- product", "Plan: 0 to create, 1 to update, 2 to delete.",
		`+ Model smart: reasoning`,
		`Default Model: fast (automatic) → fast`,
		`Agent main · Storages: +docs`,
		`Agent main · Memory: none → read`,
		`Agent main · Effective Models: +smart`,
		`- Plan old`,
		"removed Plans deny tokens and queued inputs bound to them",
		"local Agent changes apply to queued inputs at Run start",
		"IRREVERSIBLE App-owned Users/conversations/Files", "IRREVERSIBLE Agent-owned configuration", "ordinary conversation history preserved", "physical cleanup asynchronous",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	for _, unwanted := range []string{"private-test", "agents.form", "limits", "Policy"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("unexpected %s in %s", unwanted, out)
		}
	}
	if strings.Index(out, "- old") > strings.Index(out, "~ other") {
		t.Fatal("wrong semantic order", out)
	}

}

func TestAppWholeProjectPruneReadSetAndEmptyGuards(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct {
		name, definition, want string
		prune, completeReadSet bool
		plans, writes          int
	}{
		{"empty prune is not delete all", "", "no resource definitions", true, true, 0, 0},
		{"omitted app", modelYAML, "stack_prune_required", false, true, 1, 0},
		{"prune allows omission", modelYAML, "", true, true, 1, 1},
		{"malformed app read-set", appYAML, "invalid_response", false, false, 1, 0},
		{"complete app read-set", appYAML, "", false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			definition := tc.definition
			if definition != "" {
				path := "models/smart.yaml"
				if definition == appYAML {
					definition = strings.Replace(definition, "name: product", "name: saved", 1)
					path = "apps/saved.yaml"
				}
				writeFiles(t, root, map[string]string{path: definition})
			}
			plans, writes := 0, 0
			binding := object{"kind": "app", "slug": "saved", "id": "app_0123456789ABCDEF"}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project",`+testProjectOwner+`"status":"active","name":"Safe"}`)
				case strings.HasSuffix(r.URL.Path, "/stack/plan"):
					plans++
					if tc.want == "stack_prune_required" {
						w.WriteHeader(http.StatusConflict)
						io.WriteString(w, `{"error":{"code":"stack_prune_required"}}`)
						return
					}
					v, _ := decodeJSON([]byte(validReadSetJSON), false)
					readSet := obj(v)
					if tc.completeReadSet {
						readSet["bindings"] = append(list(readSet["bindings"]), binding)
						readSet["resources"] = append(list(readSet["resources"]), object{"kind": "app", "id": binding["id"], "etag": "opaque"})
					} else {
						delete(readSet, "resources")
					}
					io.WriteString(w, wire(object{"version": 1, "read_set": readSet, "changes": []any{}}))
				case strings.HasSuffix(r.URL.Path, "/stack/apply"):
					writes++
					io.WriteString(w, `{"version":1,"changed":false,"resources":[]}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer s.Close()
			env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic", "OPENAI_TEST": "synthetic-key"}
			o := Options{Command: "apply", Root: root, API: s.URL, Project: "id:prj_0123456789ABCDEF", Yes: true, NonInteractive: true, Prune: tc.prune}
			r := runner{ctx: context.Background(), env: env, errOut: io.Discard}
			_, err := r.run(o)
			var api *APIError
			var got string
			if errors.As(err, &api) {
				got = api.Code
			} else if err != nil {
				got = err.Error()
			}
			if (tc.want == "") != (err == nil) || !strings.Contains(got, tc.want) || plans != tc.plans || writes != tc.writes {
				t.Fatal("wrong whole-Project guard", got, plans, writes)
			}
		})
	}
}

func TestLinkChecksCancellationAndConcurrentNoOp(t *testing.T) {
	const old = "prj_0000000000000001"
	const next = "prj_0000000000000002"
	for _, scenario := range []string{"cancel", "concurrent", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			binding := filepath.Join(root, ".aimount/project.json")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
					return
				case "/v0/projects/" + old:
					switch scenario {
					case "cancel":
						cancel()
						return
					case "concurrent":
						if err := atomicJSON(binding, object{"project_id": next, "api_url": "http://" + req.Host}); err != nil {
							t.Error(err)
						}
					}
				case "/v0/projects/" + next:
				default:
					t.Error("unexpected request", req.URL.Path)
					w.WriteHeader(404)
					return
				}
				io.WriteString(w, `{"id":"`+strings.TrimPrefix(req.URL.Path, "/v0/projects/")+`","slug":"store","name":"Store",`+testProjectOwner+`"status":"active"}`)
			}))
			defer server.Close()
			writeFiles(t, root, map[string]string{".aimount/project.json": wire(object{"project_id": old, "api_url": server.URL})})
			before, err := os.Stat(binding)
			if err != nil {
				t.Fatal(err)
			}
			selected, want, exit := old, old, 0
			if scenario == "cancel" {
				selected, exit = next, 3
			} else if scenario == "concurrent" {
				want, exit = next, 2
			}
			var out bytes.Buffer
			got := Main(ctx, []string{"link", "id:" + selected, "--dir", root, "--yes", "--api-url", server.URL}, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &out)
			server.Close()
			after, err := os.Stat(binding)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(binding)
			if err != nil || got != exit || !bytes.Contains(data, []byte(want)) || (exit == 0) != strings.Contains(out.String(), "Project linked") || (scenario != "concurrent" && !os.SameFile(before, after)) {
				t.Fatal("wrong link outcome", got, err, &out)
			}
			if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
				t.Fatal("unexpected ignore rewrite")
			}
		})
	}
}
