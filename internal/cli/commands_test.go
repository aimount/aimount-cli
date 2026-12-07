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
			w.Write([]byte(`{"id":"prj_0123456789ABCDEF","slug":"example_project","status":"active","name":"Synthetic"}`))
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
			w.Write([]byte(`{"version":1,"models":[],"tools":[],"agents":[],"applications":[]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	base := []string{"--root", root, "--project", "prj_0123456789ABCDEF", "--api-url", s.URL, "--output", "json"}
	env := map[string]string{"AIMOUNT_TOKEN": "synthetic-token", "OPENAI_TEST": "synthetic-key"}
	r := runner{ctx: context.Background(), in: strings.NewReader(""), errOut: &bytes.Buffer{}, env: env}
	pullOptions, e := parseOptions([]string{"pull", "--root", t.TempDir(), "--project", "prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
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
	o, e = parseOptions(append([]string{"apply", "--auto-approve"}, base...), env, false)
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

func TestSemanticInstructionAndToolSet(t *testing.T) {
	out := semantic(object{"changes": []any{object{"kind": "agent", "slug": "support", "operation": "UPDATE", "before": object{"instruction": "Old", "tools": []any{object{"slug": "lookup", "contract": "v1"}}}, "after": object{"instruction": "New\x1b", "tools": []any{object{"slug": "lookup", "contract": "v2"}}}}}})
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
	if locator("model", "a_b", "c", "key", nil) == locator("model", "a", "b_c", "key", nil) {
		t.Fatal("generated locator collision")
	}
}

func TestExportPlanToolsBelongToLocalAgent(t *testing.T) {
	g := emptyGraph()
	g.Tools = []object{{"slug": "lookup", "spec": object{}}, {"slug": "other", "spec": object{}}}
	g.Agents = []object{{"slug": "support", "spec": object{"tools": []any{object{"slug": "lookup"}}}}}
	rule := object{"tools": object{"allowed": []any{object{"slug": "lookup"}}}}
	g.Applications = []object{{"slug": "product", "spec": object{"models": object{}, "agents": object{"main": object{"agent": object{"slug": "support"}}}, "plans": object{"plus": object{"agents": object{"main": rule}}}}}}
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
	g.Applications = []object{{"slug": "product", "archived": true, "spec": object{"name": "Product", "models": object{}, "agents": object{}, "tool_endpoint": object{"url_source": "env"}}}}
	local := emptyGraph()
	local.Applications = []object{maps.Clone(g.Applications[0])}
	local.Applications[0]["slug"] = "old_product"
	bindings := []any{object{"kind": "application", "slug": "product", "id": "app_0000000000000001"}, object{"kind": "application", "slug": "old_product", "id": "app_0000000000000001"}}
	for _, changed := range []bool{false, true} {
		root := t.TempDir()
		files, e := render(local, map[string]string{"application/old_product/tool_endpoint/url": "MY_URL"})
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
				io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","status":"active","name":"Safe"}`)
			case strings.HasSuffix(r.URL.Path, "/stack/bindings"):
				reads++
				bs := append([]any{}, bindings...)
				if changed && reads == 2 {
					bs[1] = object{"kind": "application", "slug": "old_product", "id": "app_0000000000000002"}
				}
				io.WriteString(w, wire(object{"version": 1, "bindings": bs}))
			case strings.HasSuffix(r.URL.Path, "/stack"):
				io.WriteString(w, wire(g))
			default:
				w.WriteHeader(404)
			}
		}))
		o, e := parseOptions([]string{"pull", "--force", "--root", root, "--project", "prj_0123456789ABCDEF", "--api-url", s.URL}, map[string]string{"AIMOUNT_TOKEN": "synthetic"}, false)
		if e != nil {
			t.Fatal(e)
		}
		r := runner{ctx: context.Background(), env: map[string]string{"AIMOUNT_TOKEN": "synthetic"}, errOut: io.Discard}
		withoutForce := o
		withoutForce.Force = false
		_, err := r.run(withoutForce)
		var refused *CommandError
		if !errors.As(err, &refused) || refused.Code != "force_required" || reads != 0 {
			t.Fatalf("existing snapshot should require force before requesting Stack bindings: %v", err)
		}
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
			if e != nil || wire(i.locators) != `{"application/product/tool_endpoint/url":"MY_URL"}` {
				t.Fatal(i, e)
			}
			if _, e := os.Stat(filepath.Join(root, "applications/old_product.yaml")); !os.IsNotExist(e) {
				t.Fatal("renamed Application file kept", e)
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
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","status":"active","name":"Safe"}`)
				case strings.HasSuffix(r.URL.Path, "/stack/bindings"):
					io.WriteString(w, `{"version":1,"bindings":[]}`)
				case strings.HasSuffix(r.URL.Path, "/stack"):
					io.WriteString(w, wire(g))
				default:
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			env := map[string]string{"AIMOUNT_TOKEN": "synthetic"}
			o, err := parseOptions([]string{"pull", "--force", "--root", root, "--project", "prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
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
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","status":"active","name":"Safe"}`)
		case strings.HasSuffix(r.URL.Path, "/stack"):
			io.WriteString(w, wire(g))
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	env := map[string]string{"AIMOUNT_TOKEN": "synthetic"}
	o, e := parseOptions([]string{"pull", "--root", root, "--project", "prj_0123456789ABCDEF", "--api-url", s.URL}, env, false)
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

func TestExportApplicationCompleteReferencesAndLifecycle(t *testing.T) {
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
			writeFiles(t, root, map[string]string{"applications/product.yaml": applicationYAML})
			g, err := load(root, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			a := g.group("application")[0]
			a["archived"] = tc.appArchived
			obj(a["spec"])["models"] = tc.models
			obj(a["spec"])["agents"] = tc.agents
			if tc.local {
				g.Agents = []object{{"slug": "main", "archived": tc.agentArchived, "spec": object{"tools": []any{}}}}
			}
			err = validateExportGraph(g)
			if (err == nil) != tc.valid {
				t.Fatal("wrong complete Application validation", err)
			}
		})
	}
}

func TestApplicationSemanticSetsAndAccurateErasureScope(t *testing.T) {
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
		object{"kind": "application", "slug": "product", "operation": "DELETE", "runtime_cascade": true},
		object{"kind": "agent", "slug": "old", "operation": "DELETE", "erasure_scope": []any{"configuration"}},
		object{"kind": "application", "slug": "other", "operation": "UPDATE", "before": before, "after": after},
	}}
	out := semantic(plan)
	for _, want := range []string{
		`models.smart: null → {"model":{"slug":"reasoning"}}`,
		`default_model: null → "fast"`,
		`agents.main.storages: null → [{"slug":"docs"}]`,
		`agents.main.memory: null → "read"`,
		`effective agents.main.models: +["smart"] -[]`,
		`plans.old: {} → null`,
		"removed Plans deny tokens and queued inputs bound to them",
		"local Agent changes apply to queued inputs at Run start",
		"IRREVERSIBLE Application-owned Users/conversations/Files", "IRREVERSIBLE Agent-owned configuration", "ordinary conversation history preserved", "physical cleanup asynchronous",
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
	if strings.Index(out, "DELETE agent") > strings.Index(out, "UPDATE application") {
		t.Fatal("wrong semantic order", out)
	}
	if got := differences([]any{"smart", "fast"}, []any{"fast", "smart"}, "plans.p.agents.main.models.allowed"); len(got) != 0 {
		t.Fatal("set reorder is not a semantic change", got)
	}
	limit := func(n int) any { return object{"agents": []any{"main"}, "requests": n, "period": "1m"} }
	if got := differences([]any{limit(1)}, []any{limit(2)}, "plans.p.limits"); wire(got) != wire([]string{`plans.p.limits: [{"agents":["main"],"period":"1m","requests":1}] → [{"agents":["main"],"period":"1m","requests":2}]`}) {
		t.Fatal("changed limit not shown as rules", got)
	}
}

func TestApplicationWholeProjectPruneReadSetAndEmptyGuards(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, tc := range []struct {
		name, definition, want string
		prune, completeReadSet bool
		plans, writes          int
	}{
		{"empty prune is not delete all", "", "no resource definitions", true, true, 0, 0},
		{"omitted application", modelYAML, "stack_prune_required", false, true, 1, 0},
		{"prune allows omission", modelYAML, "", true, true, 1, 1},
		{"malformed application read-set", applicationYAML, "invalid_response", false, false, 1, 0},
		{"complete application read-set", applicationYAML, "", false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			definition := tc.definition
			if definition != "" {
				path := "models/smart.yaml"
				if definition == applicationYAML {
					definition = strings.Replace(definition, "name: product", "name: saved", 1)
					path = "applications/saved.yaml"
				}
				writeFiles(t, root, map[string]string{path: definition})
			}
			plans, writes := 0, 0
			binding := object{"kind": "application", "slug": "saved", "id": "app_0123456789ABCDEF"}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case r.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","status":"active","name":"Safe"}`)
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
						readSet["resources"] = append(list(readSet["resources"]), object{"kind": "application", "id": binding["id"], "etag": "opaque"})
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
			env := map[string]string{"AIMOUNT_TOKEN": "synthetic", "OPENAI_TEST": "synthetic-key"}
			o := Options{Command: "apply", Root: root, API: s.URL, Project: "prj_0123456789ABCDEF", Approve: true, NonInteractive: true, Prune: tc.prune}
			r := runner{ctx: context.Background(), env: env, errOut: io.Discard}
			_, err := r.run(o)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) || plans != tc.plans || writes != tc.writes {
				t.Fatal("wrong whole-Project guard", err, plans, writes)
			}
		})
	}
}
