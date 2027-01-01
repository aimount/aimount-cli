package cli

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEnvironmentQuotaPeriodReview(t *testing.T) {
	impact := object{"removed_plans": []any{}, "removed_quotas": []any{}, "retired_quotas": []any{"daily"}, "affected_users": 4, "closing_balances": 3, "cancelled_pending_grants": 1, "reassigned_users": 0}
	var out strings.Builder
	writeEnvironmentPlan(&out, object{"read_set": object{"access_impact": impact}})
	if !strings.Contains(out.String(), "daily") || !strings.Contains(out.String(), "Close active balances: 3") || !strings.Contains(out.String(), "Cancel pending Grants: 1") {
		t.Fatal("wrong retirement review", out.String())
	}
}

func TestEnvironmentApplyManualReplay(t *testing.T) {
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	const path = managementBase + "apps/" + app + "/environments/" + env + "/stack/"
	for _, tc := range []struct {
		name, input string
		ci          bool
		want        int
	}{{"explicit retry", "y\n", false, 2}, {"decline", "n\n", false, 1}, {"CI", "y\n", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var attempts, plans int
			var firstBody, firstKey string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				body, _ := io.ReadAll(req.Body)
				result := object{"app_id": app, "environment_id": env, "changed": true, "changes": []any{object{"kind": "storage", "operation": "create", "slug": "manual"}}, "retained": []any{}, "endpoints_hidden": false}
				switch req.URL.Path {
				case path + "plan":
					plans++
					result["read_set"] = object{"environment_id": env, "membership_incarnation": "instance", "membership_version": 1, "membership_access_epoch": 1, "app_lifecycle_epoch": 1, "graph_digest": strings.Repeat("a", 64), "resources": []any{}, "credentials": []any{}}
				case path + "apply":
					attempts++
					key := req.Header.Get("Idempotency-Key")
					if attempts == 1 {
						firstBody, firstKey = string(body), key
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
						return
					}
					if key != firstKey || string(body) != firstBody || !strings.HasPrefix(key, "s1.") || !strings.Contains(firstBody, "read_set") {
						t.Error("retry changed operation")
					}
				default:
					t.Error(req.URL.Path)
				}
				io.WriteString(w, wire(result))
			}))
			defer srv.Close()
			var diag strings.Builder
			r := runner{ctx: t.Context(), in: strings.NewReader(tc.input), errOut: &diag}
			_, err := r.syncStack(newClient(srv.URL, "synthetic"), Options{Command: "apply", Yes: true, NonInteractive: tc.ci}, app, env, object{"storages": object{"manual": object{"name": "Manual", "enabled": true}}}, false)
			mu.Lock()
			defer mu.Unlock()
			if (err == nil) != (tc.want == 2) || attempts != tc.want || plans != 1 {
				t.Fatal("wrong manual recovery", err, attempts, plans)
			}
		})
	}
}

func TestEnvironmentPlanExplainsChanges(t *testing.T) {
	app, env := "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	changes := []any{
		object{"kind": "model", "slug": "chat", "operation": "update", "before": object{"enabled": true}, "after": object{"enabled": false}, "impact": object{"agents": []any{"support"}, "plans": []any{"paid"}, "lost_defaults": []any{"paid/support/quick"}, "transcription": true, "private": "do-not-print"}},
		object{"kind": "agent", "slug": "support", "operation": "update", "previous_revision": 3, "before": object{"enabled": true, "instruction": "old", "modes": object{"quick": object{"model": "small"}}}, "after": object{"enabled": false, "instruction": "new", "modes": object{"quick": object{"model": "large"}}, "private": "do-not-print"}},
		object{"kind": "tool", "slug": "lookup", "operation": "delete", "previous_revision": 1},
		object{"kind": "integration", "slug": "", "operation": "update", "after": object{"tool_endpoint": object{"url_source": "env", "url": "https://private.example/secret"}}},
	}
	plan, err := stackResponse(object{"app_id": app, "environment_id": env, "changed": true, "changes": changes, "retained": []any{}, "endpoints_hidden": false, "read_set": object{"environment_id": env, "resources": []any{}, "credentials": []any{}, "graph_digest": strings.Repeat("a", 64), "membership_version": 1, "membership_access_epoch": 1, "app_lifecycle_epoch": 1, "membership_incarnation": "member"}}, app, env, true)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	writeEnvironmentPlan(&out, plan)
	for _, word := range []string{"revision 3", "Disabled", "Instructions changed", "quick", "small", "large", "irreversible", "env", "Affected Agents: [support]", "Affected Plans: [paid]", "Lost defaults: [paid/support/quick]", "Dictation"} {
		if !strings.Contains(out.String(), word) {
			t.Error("missing", word, out.String())
		}
	}
	if strings.Contains(wire(plan)+out.String(), "private.example") || strings.Contains(wire(plan)+out.String(), "do-not-print") {
		t.Fatal("unsafe plan")
	}
}

func TestEnvironmentRetainedStorage(t *testing.T) {
	app, env := "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	for _, name := range []string{"storage/manual", "storage/../foo", "storage/", "storage/x\nprivate"} {
		_, err := stackResponse(object{"app_id": app, "environment_id": env, "changed": false, "changes": []any{}, "retained": []any{name}, "endpoints_hidden": false}, app, env, false)
		if (err == nil) != (name == "storage/manual") {
			t.Fatal("wrong retained Storage", name, err)
		}
	}
}

func TestEnvironmentMergeSelection(t *testing.T) {
	missing := []object{{"kind": "storage", "slug": "faq", "decision": "delete", "source_missing": true}}
	if s, err := mergeSelections(Options{}, missing); err != nil || len(s) != 0 {
		t.Error("implicit Storage deletion", s, err)
	}
	missing[0]["decision"] = "conflict"
	if _, err := mergeSelections(Options{Take: []string{"storage/faq"}}, missing); err == nil {
		t.Error("accepted Storage deletion during conflict")
	}
	if s, err := mergeSelections(Options{Keep: []string{"storage/faq"}}, missing); err != nil || len(s) != 1 {
		t.Error("cannot retain target", err)
	}
	diffs := []object{{"kind": "tool", "slug": "lookup", "decision": "update"}, {"kind": "agent", "slug": "private", "decision": "conflict", "local": true}, {"kind": "access", "slug": "", "decision": "keep"}}
	for _, o := range []Options{{Yes: true}, {Take: []string{"agent/private"}, IncludeLocal: true}, {Keep: []string{"agent/private"}, IncludeLocal: true}} {
		s, err := mergeSelections(o, diffs)
		if err != nil || len(s) != 1 {
			t.Fatal("selection", err, s)
		}
		if len(o.Take)+len(o.Keep) == 0 && obj(s[0])["slug"] != "lookup" || len(o.Keep) > 0 && obj(s[0])["resolution"] != "target" {
			t.Fatal("wrong selection", s)
		}
	}
	for _, o := range []Options{{Take: []string{"agent/private"}}, {Take: []string{"access"}}, {Take: []string{"tool/lookup"}, Keep: []string{"tool/lookup"}}, {Take: []string{"agent/missing"}}, {IncludeLocal: true}} {
		if _, err := mergeSelections(o, diffs); err == nil {
			t.Fatal("unsafe selection", o)
		}
	}
}

func TestEnvironmentCredentials(t *testing.T) {
	const app, env, id = "app_0123456789ABCDEF", "env_0123456789ABCDEF", "0123456789ABCDEF"
	const base = managementBase + "apps/" + app + "/environments/"
	dir := t.TempDir()
	value := strings.Repeat("A", 43)
	var issued, revoked int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","management":{"resources":{"app_credentials":true,"webhook_secrets":true}}}}`)
		case managementBase + "organizations/org_0123456789ABCDEF":
			io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
		case managementBase + "apps/" + app:
			io.WriteString(w, `{"id":"`+app+`","name":"Shop","slug":"shop","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
		case base + "resolve?id=" + env:
			io.WriteString(w, `{"app_id":"`+app+`","id":"`+env+`","slug":"production","type":"production"}`)
		case base + env + "/keys", base + env + "/integration/tools/secrets", base + env + "/integration/events/secrets":
			if r.Method == "POST" {
				issued++
				w.WriteHeader(201)
				if strings.HasSuffix(r.URL.Path, "keys") {
					io.WriteString(w, `{"environment_id":"`+env+`","id":"`+id+`","token":"aim_runtime_`+id+`_`+value+`"}`)
				} else {
					io.WriteString(w, `{"name":"library","id":"`+id+`","secret":"whsec_`+value+`"}`)
				}
				return
			}
			io.WriteString(w, `{"environment_id":"`+env+`","items":[{"id":"`+id+`","name":"library","created_at":"2026-12-29T00:00:00Z","expires_at":null,"unexpected":"`+value+`"}],"next_cursor":null}`)
		case base + env + "/keys/" + id, base + env + "/integration/tools/secrets/" + id, base + env + "/integration/events/secrets/" + id:
			if r.Method != "DELETE" {
				t.Error("unexpected method")
			}
			revoked++
			w.WriteHeader(204)
		default:
			t.Error("unexpected path", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	for _, channel := range []string{"", "tools", "events"} {
		kind := "api-key"
		if channel != "" {
			kind = "webhook-secret"
		}
		path := filepath.Join(dir, kind+channel)
		for _, action := range []string{"create", "list", "revoke"} {
			args := []string{"app", kind, action, "id:" + app, "--env", "id:" + env, "--dir", dir, "--json"}
			if channel != "" {
				args = append(args, "--channel", channel)
			}
			if action == "create" {
				args = append(args, "--out", path, "--name", "library")
			}
			if action == "revoke" {
				args = append(args, id, "--yes")
			}
			var out, diag strings.Builder
			code := Main(t.Context(), args, map[string]string{"AIMOUNT_API_URL": srv.URL, "AIMOUNT_ACCESS_TOKEN": "test"}, os.Stdin, &out, &diag)
			if code != 0 || !strings.Contains(out.String(), env) || strings.Contains(out.String()+diag.String(), value) || channel != "" && !strings.Contains(out.String(), `"channel":"`+channel+`"`) {
				t.Fatal("wrong environment credential result", code, out.String(), diag.String())
			}
		}
		raw, err := os.ReadFile(path)
		if err != nil || !strings.HasSuffix(strings.TrimSpace(string(raw)), value) {
			t.Fatal("missing private file", err)
		}
	}
	if issued != 3 || revoked != 3 {
		t.Fatal("wrong write count", issued, revoked)
	}
}

func TestEnvironmentApplyDestinationConsent(t *testing.T) {
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	dir := t.TempDir()
	writeFiles(t, dir, assistantFiles())
	const stack = managementBase + "apps/" + app + "/environments/" + env + "/stack/"
	var writes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case managementBase + "organizations/org_0123456789ABCDEF":
			io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
		case managementBase + "apps/" + app:
			io.WriteString(w, `{"id":"`+app+`","name":"Shop","slug":"shop","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
		case managementBase + "apps/" + app + "/environments/resolve?slug=staging":
			io.WriteString(w, `{"app_id":"`+app+`","id":"`+env+`","slug":"staging","type":"development"}`)
		case stack + "plan", stack + "apply":
			data, _ := io.ReadAll(r.Body)
			result := object{"app_id": app, "environment_id": env, "changed": true, "changes": []any{object{"kind": "model", "operation": "update", "slug": "smart"}}, "retained": []any{}, "endpoints_hidden": false, "future": "private-field"}
			if r.URL.Path == stack+"plan" {
				if strings.Contains(string(data), "OPENAI_TEST") || strings.Contains(string(data), "fixture-key") || r.Header.Get("Idempotency-Key") != "" {
					t.Error("secret in plan")
				}
				result["read_set"] = object{"environment_id": env, "membership_incarnation": "instance", "membership_version": 1, "membership_access_epoch": 1, "app_lifecycle_epoch": 1, "graph_digest": strings.Repeat("a", 64), "resources": []any{}, "credentials": []any{object{"slug": "smart", "id": "mdl_0123456789ABCDEF", "target": "primary", "action": "replace", "expected_version": 2, "previous_destination": "openai_compatible https://example.org", "destination": "openai", "destination_digest": strings.Repeat("a", 64)}}}
				obj(result["read_set"])["access_impact"] = object{"removed_plans": []any{"trial"}, "removed_quotas": []any{"monthly"}, "affected_users": 12, "fallback_plan": "free", "retired_quotas": []any{"monthly"}, "reassigned_users": 2, "closing_balances": 4, "cancelled_pending_grants": 1}
			} else {
				writes++
				if !strings.Contains(string(data), `"allow_access_removal":true`) {
					t.Error("missing separate Access approval")
				}
				if !strings.Contains(string(data), `"allow_key_destination_change":true`) || !strings.Contains(string(data), `"credentials":{"smart":{"primary":"fixture-key"}}`) || !strings.HasPrefix(r.Header.Get("Idempotency-Key"), "s1.") {
					t.Error("missing approval or credentials")
				}
			}
			io.WriteString(w, wire(result))
		default:
			t.Error("unexpected request", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	for i, args := range [][]string{{"plan"}, {"apply", "--yes"}, {"apply", "--yes", "--allow-key-destination-change"}, {"apply", "--yes", "--allow-key-destination-change", "--allow-access-removal"}} {
		var out, diag strings.Builder
		code := Main(t.Context(), append(args, "--dir", dir, "--app", "id:"+app, "--env", "staging", "--json"), map[string]string{"AIMOUNT_API_URL": srv.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic", "OPENAI_TEST": "fixture-key"}, os.Stdin, &out, &diag)
		if (code == 0) != (i == 0 || i == 3) || strings.Contains(out.String()+diag.String(), "fixture-key") || strings.Contains(out.String(), "private-field") || i == 1 && !strings.Contains(out.String(), "destination_change") || i == 2 && !strings.Contains(out.String(), "access_removal") {
			t.Fatal("wrong approval", code, out.String(), diag.String())
		}
	}
	if writes != 1 {
		t.Fatal("wrong write count", writes)
	}
	var out, diag strings.Builder
	code := Main(t.Context(), []string{"apply", "--require-empty", "--yes", "--dir", dir, "--app", "id:" + app, "--env", "staging", "--json"}, map[string]string{"AIMOUNT_API_URL": srv.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &diag)
	if code == 0 || !strings.Contains(out.String(), `"not_empty"`) || writes != 1 {
		t.Fatal("unconfirmed empty target", out.String())
	}
}

func TestEnvironmentPullRetargetedConnection(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, assistantFiles())
	local, _, err := buildEnvironment(t.Context(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, changed := range []bool{false, true} {
		remote, _, err := buildEnvironment(t.Context(), dir, "")
		if err != nil {
			t.Fatal(err)
		}
		bindStackInputs(remote)
		n := objects(obj(obj(remote["models"])["smart"])["connections"])[0]
		if changed {
			n["provider"] = "custom"
			n["api"] = "responses"
			n["base_url"] = "https://other.example/api"
		}
		pulled, err := portableStack(remote, local, false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(wire(pulled), "OPENAI_TEST") == changed {
			t.Fatal("wrong key locator after origin change", changed)
		}
	}
}

func TestEnvironmentPullVariableDestinations(t *testing.T) {
	graph := object{"models": object{}, "agents": object{}, "tools": object{}, "storages": object{}, "app": object{"tool_endpoint": object{"url_source": "env"}, "event_endpoint": object{"url_source": "env", "events": []any{"run.failed"}}}}
	local := object{"app": object{"tool_endpoint": object{"var": "CUSTOM_TOOLS"}}}
	s, err := portableStack(graph, local, false)
	if err != nil || !strings.Contains(wire(s), "CUSTOM_TOOLS") || !strings.Contains(wire(s), "AIMOUNT_EVENT_URL") || strings.Contains(wire(s), "url_source") {
		t.Fatal("wrong endpoint locators", err)
	}
}

func TestModelCatalogSample(t *testing.T) {
	const item = `{"provider":"openai","api":"responses","base_url":"https://api.openai.com/v1","model":"reference","slug":"suggested","name":"Suggested","matched":true,"limits":{"context_window_tokens":16384,"max_input_tokens":12000,"max_output_tokens":4096,"default_output_tokens":1024,"future":9},"capabilities":{"input_modalities":["text","image"],"output_modalities":["text"]},"effort":{"allowed":["low"],"default":"low"},"cost":{"input_tokens":"2","output_tokens":"3","tiers":[{"above_input_tokens":4000,"input_tokens":"4","output_tokens":"6","reasoning_tokens":"7"}]},"pricing":{"multiplier":"8"},"credentials":{"api_key":"ignored"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/model-catalog") {
			t.Error("unexpected write or lookup")
		}
		io.WriteString(w, `{"items":[`+item+`,`+strings.Replace(item, `"openai"`, `"other"`, 1)+`]}`)
	}))
	defer srv.Close()
	var diag strings.Builder
	r := runner{ctx: t.Context(), errOut: &diag}
	dir := t.TempDir()
	files := assistantFiles()
	files["models/smart.yaml"] = strings.Replace(files["models/smart.yaml"], "provider: openai", "provider: custom\n      api: responses\n      base_url: https://gateway.example/v1", 1) + "  cost: {input_tokens: '1', output_tokens: '1'}\n  pricing: {multiplier: '1.5'}\n"
	writeFiles(t, dir, files)
	target := object{"app": object{"id": "app_0123456789ABCDEF"}, "environment": object{"id": "env_0123456789ABCDEF", "slug": "production"}}
	get := func(args ...string) object {
		t.Helper()
		o, err := parseOptions(append([]string{"model", "--dir", dir}, args...), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		_, team, err := buildEnvironment(t.Context(), dir, "")
		if err != nil {
			t.Fatal(err)
		}
		v, err := r.modelCatalog(newClient(srv.URL, "op"), o, target, team)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	items := get("catalog", "--match", "proxy/reference")
	if len(list(items["items"])) != 2 || strings.Contains(wire(items), "ignored") {
		t.Fatal("ambiguous catalog")
	}
	const key = "openai/responses/reference"
	direct := get("sample", key)
	if direct["slug"] != "suggested" || strings.Contains(wire(direct), "future") || obj(direct["spec"])["pricing"] != nil {
		t.Fatal("bad template", direct)
	}
	writeFiles(t, dir, map[string]string{"models/suggested.yaml": yamlString(direct)})
	offline(t, dir, true, "render", "--json")
	for _, rates := range []bool{false, true} {
		args := []string{"sample", key, "--custom", "smart"}
		if rates {
			args = append(args, "--rates")
		}
		doc := get(args...)
		s := obj(doc["spec"])
		n := objects(s["connections"])[0]
		if n["model"] != "test" || n["provider"] != "custom" || n["base_url"] != "https://gateway.example/v1" || !strings.Contains(wire(n), "OPENAI_TEST") || obj(s["pricing"])["multiplier"] != "1.5" || strings.Contains(wire(s), "reasoning_tokens") != rates || strings.Contains(wire(s), "12000") == rates {
			t.Fatal("mixed sample with route, pricing or rates", doc)
		}
	}
	if !strings.Contains(diag.String(), "openai/responses/reference") || !strings.Contains(diag.String(), "gateway") {
		t.Fatal("missing source warning")
	}
}

func TestDraftConnectionReview(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var body object
		if req.Method != "POST" || req.URL.Path != "/v1/management/apps/app_0123456789ABCDEF/environments/env_0123456789ABCDEF/connection-test" || req.Header.Get("Idempotency-Key") != "" || json.NewDecoder(req.Body).Decode(&body) != nil || body["api_key"] != "test-value" || body["effort"] != "high" || body["api"] != "anthropic_messages" || body["slug"] != nil {
			t.Error("unexpected probe")
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer srv.Close()
	var diag strings.Builder
	r := runner{ctx: t.Context(), errOut: &diag, env: map[string]string{"OPENAI_TEST": "test-value"}}
	o := Options{Root: t.TempDir(), Command: "model", Args: []string{"probe", "smart"}, NonInteractive: true}
	files := assistantFiles()
	files["models/smart.yaml"] = strings.Replace(strings.Replace(files["models/smart.yaml"], "  type: language", "  type: language\n  effort: {allowed: [high]}", 1), "provider: openai", "provider: custom\n      api: anthropic_messages\n      base_url: https://provider.example/v1", 1)
	writeFiles(t, o.Root, files)
	probe := func() error {
		graph, _, err := buildEnvironment(t.Context(), o.Root, "")
		if err != nil {
			return err
		}
		_, err = r.probeDraft(newClient(srv.URL, "op"), o, "app_0123456789ABCDEF", "env_0123456789ABCDEF", graph, true)
		return err
	}
	if err := probe(); err == nil || calls.Load() != 0 {
		t.Fatal("sent without confirmation")
	}
	o.Yes = true
	if err := probe(); err == nil || calls.Load() != 0 {
		t.Fatal("a local locator selected a secret without an explicit source")
	}
	o.FromEnv = "OPENAI_TEST"
	if err := probe(); err == nil || calls.Load() != 1 || !strings.Contains(diag.String(), "provider.example") || strings.Contains(diag.String(), "test-value") {
		t.Fatal("unsafe draft or repeated send", err, calls.Load())
	}
}

func TestCustomContractAdmission(t *testing.T) {
	dir := t.TempDir()
	files := assistantFiles()
	const model = "models/smart.yaml"
	raw := strings.Replace(files[model], "provider: openai", "provider: custom\n      api: responses\n      base_url: https://gateway.example/v1\n      enabled: false\n      contract: {max_input_tokens: 3000, effort: [], tools: false}", 1)
	files[model] = raw
	writeFiles(t, dir, files)
	if got := offline(t, dir, true, "render", "--json"); !strings.Contains(got, `"effort":[]`) {
		t.Fatal("lost provider omission")
	}
	writeFiles(t, dir, map[string]string{model: strings.Replace(raw, "enabled: false", "enabled: true", 1)})
	offline(t, dir, false, "render")
	writeFiles(t, dir, map[string]string{model: strings.Replace(strings.Replace(raw, "enabled: false", "enabled: true", 1), "tools: false", "tools: true", 1)})
	offline(t, dir, false, "render")
	writeFiles(t, dir, map[string]string{model: strings.Replace(strings.Replace(strings.Replace(raw, "enabled: false", "enabled: true", 1), "tools: false", "tools: true", 1), "limits: {", "limits: {max_input_tokens: 3000, ", 1)})
	offline(t, dir, true, "render")
}

func TestEnvironmentCustomLanguage(t *testing.T) {
	for _, api := range []string{"responses", "chat_completions", "anthropic_messages", "google_generative_ai"} {
		dir := t.TempDir()
		files := assistantFiles()
		base := "provider: custom\n      api: " + api + "\n      base_url: https://provider.example/v1"
		if api == "chat_completions" {
			base += "\n      thinking: disabled\n      output_token_parameter: max_tokens"
		}
		file := strings.Replace(files["models/smart.yaml"], "provider: openai", base, 1)
		file += "  cost: {input_tokens: '1', output_tokens: '2', cache_write_tokens: '1.25', reasoning_tokens: '2.5'}\n"
		files["models/smart.yaml"] = file
		writeFiles(t, dir, files)
		if got := offline(t, dir, true, "render", "--json"); !strings.Contains(got, `"provider":"custom"`) {
			t.Fatal("wrong provider")
		}
		for _, bad := range []string{strings.Replace(file, "custom", "openai_compatible", 1), strings.Replace(file, "api: "+api, "", 1), strings.Replace(file, "base_url: https://provider.example/v1", "", 1)} {
			writeFiles(t, dir, map[string]string{"models/smart.yaml": bad})
			offline(t, dir, false, "render")
		}
	}
}

func TestEnvironmentCompaction(t *testing.T) {
	root := t.TempDir()
	files := assistantFiles()
	files["models/smart.yaml"] = strings.Replace(files["models/smart.yaml"], "  type: language", "  type: language\n  effort: {allowed: [low, none], default: low}", 1)
	files["agents/help/agent.yaml"] += "\n  compaction: {effort: none}"
	files["app.yaml"] = "compaction: {model: smart, effort: low}"
	writeFiles(t, root, files)
	got := offline(t, root, true, "render", "--json")
	if !strings.Contains(got, `"compaction":{"effort":"none"}`) || !strings.Contains(got, `"compaction":{"effort":"low","model":"smart"}`) {
		t.Fatal(got)
	}
	for _, bad := range []string{"{}", "{model: missing}", "{model: smart, effort: high}", "{effort: bogus}", "{model: smart, key: secret}"} {
		writeFiles(t, root, map[string]string{"app.yaml": "compaction: " + bad})
		offline(t, root, false, "render")
	}
	writeFiles(t, root, map[string]string{"app.yaml": "compaction: null"})
	if got := offline(t, root, true, "render", "--json"); !strings.Contains(got, `"compaction":null`) {
		t.Fatal(got)
	}
}

func TestEnvironmentCustomDictation(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"models/voice.yaml": `version: 1
kind: model
slug: voice
spec:
  name: Voice
  type: speech_to_text
  limits: {max_audio_duration_seconds: 300, max_file_size_mb: 25}
  connections:
    - slug: primary
      name: Custom
      provider: custom
      api: audio_transcriptions
      base_url: https://voice.example/v1
      model: cx/transcribe
      token_estimate: {audio_input_tokens_per_second: 12.5, output_tokens_per_second: 4}
      credentials: {api_key: {var: SPEECH_KEY}}
`, "app.yaml": "transcription: {model: voice, language: auto}"})
	if got := offline(t, dir, true, "render", "--json"); !strings.Contains(got, `"audio_input_tokens_per_second":"12.5"`) {
		t.Fatal("lost speech estimate")
	}
	for _, option := range []string{"prompt: hints", "language: en"} {
		writeFiles(t, dir, map[string]string{"app.yaml": "transcription: {model: voice, " + option + "}"})
		offline(t, dir, false, "render")
	}
}

func TestEnvironmentDictationDisabledExplicitly(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"app.yaml": "transcription: null\n"})
	if got := offline(t, root, true, "render", "--json"); !strings.Contains(got, `"transcription":null`) {
		t.Fatal("lost dictation removal")
	}
}

func TestEnvironmentEndpointRemovalIsExplicit(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"app.yaml": "tool_endpoint: {var: TOOLS_URL}\nevent_endpoint: {var: EVENTS_URL, events: [run.completed]}", "environments/dev/app.yaml": "tool_endpoint: null"})
	g, _, err := buildEnvironment(t.Context(), root, "dev")
	if err != nil || !strings.Contains(wire(g), `"tool_endpoint":null`) || !strings.Contains(wire(g), "EVENTS_URL") {
		t.Fatal("lost explicit intent", err)
	}
	writeFiles(t, root, map[string]string{"app.yaml": "tool_endpoint: null"})
	g, _, err = buildEnvironment(t.Context(), root, "")
	if err != nil || !strings.Contains(wire(g), `"tool_endpoint":null`) {
		t.Fatal("explicit base removal rejected", err)
	}
}

func TestPullEnvironmentLayerPreservesBase(t *testing.T) {
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	dir := t.TempDir()
	files := assistantFiles()
	files["aimount.yaml"] = "environments:\n  staging: {extends: dev}\n  dev: {}\n"
	files["environments/dev/agents/help/instruction.md"] = "Parent"
	files["environments/staging/agents/help/instruction.md"] = "Local"
	files["environments/qa/agents/help/instruction.md"] = "Sibling"
	files["app.yaml"] = "tool_endpoint: {var: PRIVATE_URL}"
	writeFiles(t, dir, files)
	g, _, err := buildEnvironment(t.Context(), dir, "dev")
	if err != nil {
		t.Fatal(err)
	}
	delete(g, "app")
	obj(obj(g["agents"])["help"])["instruction"] = "Remote\n\n"
	obj(obj(g["tools"])["lookup"])["enabled"] = false
	for _, n := range objects(obj(obj(g["models"])["smart"])["connections"]) {
		n["credentials"] = object{"mode": "api_key"}
		n["extra"] = "private-field"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			w.Write([]byte(`{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`))
		case managementBase + "organizations/org_0123456789ABCDEF":
			w.Write([]byte(`{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`))
		case managementBase + "apps/" + app:
			w.Write([]byte(`{"id":"` + app + `","name":"Shop","slug":"shop","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`))
		case managementBase + "apps/" + app + "/environments/resolve?slug=staging":
			w.Write([]byte(`{"app_id":"` + app + `","id":"` + env + `","slug":"staging","type":"development"}`))
		case managementBase + "apps/" + app + "/environments/" + env + "/stack":
			w.Write([]byte(wire(object{"version": 1, "app_id": app, "environment_id": env, "graph": g, "endpoints_hidden": true})))
		default:
			t.Error("unexpected request", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	run := func(yes bool) string {
		t.Helper()
		var out, diag strings.Builder
		args := []string{"pull", "--dir", dir, "--env", "staging", "--app", "id:" + app, "--json"}
		if yes {
			args = append(args, "--yes")
		}
		code := Main(t.Context(), args, map[string]string{"AIMOUNT_API_URL": srv.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &diag)
		if (code == 0) != yes || strings.Contains(out.String(), "private-field") {
			t.Fatal("pull", code, out.String(), diag.String())
		}
		return out.String()
	}
	run(false)
	if got := run(true); !strings.Contains(got, "hidden") {
		t.Fatal("no warning", got)
	}
	result, _, err := buildEnvironment(t.Context(), dir, "staging")
	if err != nil || obj(obj(result["agents"])["help"])["instruction"] != "Remote\n\n" || obj(obj(result["tools"])["lookup"])["enabled"] != false || !strings.Contains(wire(result), "OPENAI_TEST") || !strings.Contains(wire(result), "PRIVATE_URL") {
		t.Fatal("wrong rebuilt layer", err)
	}
	for name, before := range files {
		if strings.HasPrefix(name, "environments/staging/") {
			continue
		}
		if got, e := os.ReadFile(filepath.Join(dir, name)); e != nil || string(got) != before {
			t.Fatal("unrelated edit", name)
		}
	}
	for _, f := range []string{"models/smart.yaml", "agents/help/agent.yaml", "access.yaml", "app.yaml"} {
		if _, e := os.Stat(filepath.Join(dir, "environments/staging", f)); !os.IsNotExist(e) {
			t.Fatal("redundant layer file", f)
		}
	}
	writeFiles(t, dir, map[string]string{"tools/lookup.yaml": strings.Replace(files["tools/lookup.yaml"], "Look up a product", "Inherited after pull", 1)})
	updated, _, err := buildEnvironment(t.Context(), dir, "staging")
	if err != nil || obj(obj(updated["tools"])["lookup"])["description"] != "Inherited after pull" {
		t.Fatal("pull pinned unrelated inherited fields", err)
	}
}

func TestRemoteTypesMatchLocalWithoutReadingPrivateFields(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, assistantFiles())
	local, _, err := buildEnvironment(t.Context(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	const response = `{"app_id":"app_0123456789ABCDEF","environment_id":"env_0123456789ABCDEF","agents":{"help":["pro","quick"]},"plans":["free"],"quotas":["daily"],"tools":{"lookup":{"future":"SECRET_VALUE","input_schema":{"type":"object","properties":{"sku":{"type":"string"}},"required":["sku"],"additionalProperties":false},"output_schema":{"type":"number","minimum":1.1234567890123456789}}}}`
	for i, body := range []string{response, strings.Replace(response, env, "env_0000000000000001", 1), strings.Replace(response, `"pro"`, `"quick"`, 1), strings.Replace(response, `"input_schema"`, `"missing"`, 1), strings.Replace(response, `"plans":["free"]`, `"plans":null`, 1)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != managementBase+"apps/"+app+"/environments/"+env+"/stack/types" {
				t.Error("wrong remote target")
			}
			w.Write([]byte(body))
		}))
		remote, err := newClient(srv.URL, "fixture").remoteTypes(t.Context(), app, env)
		srv.Close()
		if i > 0 {
			if err == nil {
				t.Fatal("accepted malformed or misdirected snapshot", i)
			}
			continue
		}
		if err != nil || tsTypes(remote) != tsTypes(local) || goTypes(remote, "gen") != goTypes(local, "gen") || strings.Contains(wire(remote), "SECRET_VALUE") {
			t.Fatal("inconsistent type generation", err)
		}
	}
}

func TestEnvironmentGenerate(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "aimount")
	writeFiles(t, root, assistantFiles())
	writeFiles(t, root, map[string]string{"aimount.yaml": `generate:
  - {language: typescript, output: ../ui/app.ts}
  - {language: go, output: ../backend/gen, package: gen}`,
		"environments/dev/agents/help/agent.yaml": "spec: {modes: {pro: null}}"})
	run := func(want bool, args ...string) {
		t.Helper()
		offline(t, root, want, append([]string{"generate", "--env", "dev"}, args...)...)
	}
	run(false, "--check")
	if _, err := os.Stat(filepath.Join(parent, "ui")); !os.IsNotExist(err) {
		t.Fatal("check created output")
	}
	run(true)
	run(true, "--check")
	file := filepath.Join(parent, "ui/app.ts")
	ts, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"export type App", "help", "quick", "lookup", "sku", "daily", "free"} {
		if !strings.Contains(string(ts), word) {
			t.Fatal(string(ts))
		}
	}
	goFile := filepath.Join(parent, "backend/gen/aimount.gen.go")
	src, err := os.ReadFile(goFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), goFile, src, parser.AllErrors); err != nil || !strings.Contains(string(src), "LookupInput struct") {
		t.Fatal(err, string(src))
	}
	for _, word := range []string{"pro\"", "OPENAI_TEST", "SECRET_VALUE", "Base instruction"} {
		if strings.Contains(string(ts)+string(src), word) {
			t.Fatal(word)
		}
	}
	offline(t, root, false, "generate", "--check")
	after, _ := os.ReadFile(file)
	if string(after) != string(ts) {
		t.Fatal("check wrote stale file")
	}
	writeFiles(t, parent, map[string]string{"backend/gen/aimount.gen.go": "package handwritten"})
	offline(t, root, false, "generate")
	after, _ = os.ReadFile(file)
	if string(after) != string(ts) {
		t.Fatal("partial write before validation")
	}
	got, _ := os.ReadFile(goFile)
	if string(got) != "package handwritten" {
		t.Fatal("overwrote unrelated code")
	}
}

func assistantFiles() map[string]string {
	return map[string]string{
		"models/smart.yaml": strings.Replace(modelYAML, "  limits: {", "  type: language\n  limits: {default_output_tokens: 512, ", 1),
		"agents/help/agent.yaml": `version: 1
kind: agent
slug: help
spec:
  name: Help
  tools: [lookup]
  modes:
    quick: {name: Quick, model: smart}
    pro: {name: Pro, model: smart}
  default_mode: quick`,
		"agents/help/instruction.md": "Base instruction\n",
		"tools/lookup.yaml": `version: 1
kind: tool
slug: lookup
spec:
  name: Lookup
  description: Look up a product
  timeout_seconds: 10
  input_schema: {type: object, properties: {sku: {type: string}}, required: [sku], additionalProperties: false}
  output_schema: {type: number, minimum: 1.1234567890123456789}`,
		"access.yaml": "plans: {free: {agents: {help: {modes: [quick]}}}}\nquotas: {daily: {metric: steps, period: 1d, limit: 20}}",
	}
}

func offline(t *testing.T, root string, want bool, args ...string) string {
	t.Helper()
	var out, diag strings.Builder
	code := Main(t.Context(), append(args, "--dir", root), map[string]string{"AIMOUNT_API_URL": "bad", "OPENAI_TEST": "SECRET_VALUE", "AIMOUNT_ACCESS_TOKEN": "SECRET_VALUE"}, os.Stdin, &out, &diag)
	if (code == 0) != want || strings.Contains(out.String()+diag.String(), "SECRET_VALUE") {
		t.Fatal(args, code, out.String(), diag.String())
	}
	return out.String()
}

func TestLocalReceiversStayOnLoopback(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, assistantFiles())
	for _, field := range []string{"forward_to", "events_to"} {
		for _, address := range []string{"https://example.com:443/tools", "http://127.0.0.2:8080", "http://localhost", "http://localhost:0", "http://localhost:65536", "http://localhost:123@host:80", "http://[::ffff:127.0.0.1]:80", "http://[localhost]:80", "http://localhost:80/?token=SECRET_VALUE", "http://localhost:8080/#x", "http://localhost:80\\@host/path", "ftp://127.0.0.1:8080"} {
			writeFiles(t, root, map[string]string{"aimount.yaml": "dev:\n  " + field + ": '" + address + "'"})
			offline(t, root, false, "render")
		}
	}
	writeFiles(t, root, map[string]string{"aimount.yaml": "dev:\n  forward_to: http://localhost:8080/tools\n  events_to: https://[::1]:8443/events\n  env_file: ../.env.local"})
	if got := offline(t, root, true, "render"); strings.Contains(got, "localhost") || strings.Contains(got, ".env.local") {
		t.Fatal("local settings escaped into Stack")
	}
}

func TestForwardingRefusesRedirectAndNonlocalDial(t *testing.T) {
	client := forwardingClient()
	defer client.CloseIdleConnections()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tools" || !strings.HasPrefix(r.Host, "localhost:") {
			t.Error("unexpected destination", r.URL.Path, r.Host)
		}
		http.Redirect(w, r, "/other", 307)
	}))
	defer server.Close()
	response, err := client.Post(strings.Replace(server.URL, "127.0.0.1", "localhost", 1)+"/tools", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 307 {
		t.Fatal("redirect followed")
	}
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Fatal("system proxy enabled")
	}
	if _, err := transport.DialContext(t.Context(), "tcp", "example.invalid:443"); err == nil || err.Error() != "non-local receiver refused" {
		t.Fatal("nonlocal dial", err)
	}
}

func TestEnvironmentCostTiers(t *testing.T) {
	files := assistantFiles()
	const card = `{input_tokens: "1.234567", output_tokens: "2", tiers: [{above_input_tokens: 7, input_tokens: "3", output_tokens: "9.123456"}, {above_input_tokens: 8192, input_tokens: "12", output_tokens: "18"}]}`
	model := strings.Replace(files["models/smart.yaml"], "  connections:", "  cost: "+card+"\n  pricing: {multiplier: \"1.5\"}\n  connections:", 1)
	model = strings.Replace(model, "      name: Primary", "      name: Primary\n      cost: "+strings.Replace(card, "1.234567", "5.123456", 1), 1)
	root := t.TempDir()
	for _, bad := range []string{"", "7", "6", "8.1"} {
		files["models/smart.yaml"] = model
		if bad != "" {
			files["models/smart.yaml"] = strings.Replace(model, "above_input_tokens: 8192", "above_input_tokens: "+bad, 1)
		}
		writeFiles(t, root, files)
		got := offline(t, root, bad == "", "render", "--json")
		if bad == "" && (strings.Count(got, `"above_input_tokens":8192`) != 2 || !strings.Contains(got, `"input_tokens":"5.123456"`) || !strings.Contains(got, `"input_tokens":"1.234567"`) || !strings.Contains(got, `"multiplier":"1.5"`)) {
			t.Fatal("lost independent cost schedules", got)
		}
	}
}

func TestEnvironmentRender(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, assistantFiles())
	if got := offline(t, root, true, "render"); !strings.Contains(got, "1.1234567890123456789") || !strings.Contains(got, "OPENAI_TEST") {
		t.Fatal(got)
	}
	writeFiles(t, root, map[string]string{
		"aimount.yaml":                                "environments: {dev: {}, local: {extends: dev}, qa: {extends: local}}",
		"examples/bad/models/wrong.yaml":              "invalid",
		"environments/dev/agents/help/agent.yaml":     "spec: {name: Developer, modes: {pro: null}, tools: []}",
		"environments/dev/agents/help/instruction.md": "Inherited\n",
		"environments/local/agents/help/agent.yaml":   "override: merge\nspec: {modes: {}, memory: read}",
		"environments/local/access.yaml":              "override: replace\nplans: {}",
		"environments/local/tools/lookup.yaml":        "override: remove",
	})
	got := offline(t, root, true, "render", "--env", "qa", "--json")
	var response struct{ Result object }
	if err := json.Unmarshal([]byte(got), &response); err != nil {
		t.Fatal(err)
	}
	a := obj(obj(response.Result["agents"])["help"])
	if a["instruction"] != "Inherited\n" || a["name"] != "Developer" || a["memory"] != "read" || wire(a["tools"]) != "[]" || len(obj(a["modes"])) != 1 || strings.Contains(got, "lookup") || strings.Contains(got, "daily") || strings.Contains(got, "override") || wire(response.Result["access"]) != `{"plans":{}}` {
		t.Fatal(got)
	}
}

func TestEnvironmentRejectsDuplicateAgentAndUnsafeOutput(t *testing.T) {
	root := t.TempDir()
	files := assistantFiles()
	writeFiles(t, root, files)
	writeFiles(t, root, map[string]string{"agents/help.yaml/agent.yaml": files["agents/help/agent.yaml"], "agents/help.yaml/instruction.md": "Different"})
	offline(t, root, false, "render")
	root = t.TempDir()
	writeFiles(t, root, files)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"aimount.yaml": "generate: [{language: typescript, output: out/unsafe.ts}]"})
	offline(t, root, false, "generate")
}

func TestEnvironmentRenderRejectsInvalidGraph(t *testing.T) {
	for name, change := range map[string]map[string]string{
		"cycle":            {"aimount.yaml": "environments: {dev: {extends: a}, a: {extends: dev}}"},
		"missing":          {"aimount.yaml": "environments: {dev: {extends: a}}"},
		"missing mode":     {"agents/help/agent.yaml": "spec: {modes: {quick: null}}"},
		"bad plan":         {"access.yaml": "plans: {free: {agents: {help: {tools: [missing]}}}}"},
		"missing model":    {"models/smart.yaml": "override: remove"},
		"missing tool":     {"tools/lookup.yaml": "override: remove"},
		"invalid action":   {"tools/lookup.yaml": "override: omit"},
		"secret":           {"models/smart.yaml": "spec: {connections: [{slug: primary, name: Primary, model: test, provider: openai, credentials: {api_key: SECRET_VALUE}}]}"},
		"retired":          {"tools/lookup/contracts/v1.yaml": "{}"},
		"alias":            {"agents/help/agent.yaml": "slug: duplicate"},
		"connection limit": {"models/smart.yaml": "spec: {limits: {default_output_tokens: 1048576}}"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, assistantFiles())
			writeFiles(t, root, map[string]string{"aimount.yaml": "environments: {dev: {}}"})
			for p, v := range change {
				if p != "aimount.yaml" {
					p = "environments/dev/" + p
				}
				writeFiles(t, root, map[string]string{p: v})
			}
			offline(t, root, false, "render", "--env", "dev", "--json")
		})
	}
	root := t.TempDir()
	writeFiles(t, root, assistantFiles())
	if err := os.Symlink(root, filepath.Join(root, "environments")); err != nil {
		t.Fatal(err)
	}
	offline(t, root, false, "render", "--env", "agents")
	offline(t, root, false, "render", "--env", "../other")
}
