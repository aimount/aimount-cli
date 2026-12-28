package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDevCreateWithSkippedProviderKey(t *testing.T) {
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	dir := t.TempDir()
	writeFiles(t, dir, assistantFiles())
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != managementBase+"apps/"+app+"/environments" || !bytes.Contains(raw, []byte(`"graph":`)) || !bytes.Contains(raw, []byte(`"mode":"api_key"`)) || bytes.Contains(raw, []byte("OPENAI_TEST")) {
			t.Error("not an atomic Personal creation")
		}
		w.WriteHeader(201)
		io.WriteString(w, wire(object{"id": env, "app_id": app, "slug": "mine", "type": "personal"}))
	}))
	defer cloud.Close()
	var diag bytes.Buffer
	r := runner{ctx: t.Context(), in: strings.NewReader("y\nmine\nn\ny\n"), errOut: &diag}
	_, err := r.dev(newClient(cloud.URL, "synthetic"), Options{Root: dir, API: cloud.URL, NoWatch: true, Command: "dev"}, object{"app": object{"id": app}, "personal_enabled": true}, nil, object{"authentication": object{"management": object{"app": "write", "resources": object{"provider_credentials": true}}}})
	if err != nil || !strings.Contains(diag.String(), "smart/primary") || !strings.Contains(diag.String(), "aimount apply") {
		t.Fatal("missing repair guidance", err)
	}
}

func TestDevWatchStopsAtConsoleDivergence(t *testing.T) {
	const app, env = "app_0123456789ABCDEF", "env_0123456789ABCDEF"
	dir := t.TempDir()
	files := assistantFiles()
	files["aimount.yaml"] = "generate: [{language: typescript, output: generated.ts}]"
	files["environments/local/agents/help/instruction.md"] = "first"
	writeFiles(t, dir, files)
	var writes atomic.Int32
	var console atomic.Bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "/environments/"+env+"/stack/") || !bytes.Contains(raw, []byte(`"instruction":"`)) {
			t.Error("wrong target")
		}
		if bytes.Contains(raw, []byte("Base instruction")) {
			t.Error("ignored local layer")
		}
		state := strings.Repeat("a", 64)
		if console.Load() {
			state = strings.Repeat("b", 64)
		}
		out := object{"app_id": app, "environment_id": env, "changed": true, "state": state, "changes": []any{object{"kind": "agent", "slug": "help", "operation": "update"}}, "retained": []any{}, "endpoints_hidden": false}
		if strings.HasSuffix(r.URL.Path, "/plan") {
			out["read_set"] = object{"environment_id": env, "membership_incarnation": "instance", "membership_version": 1, "membership_access_epoch": 1, "app_lifecycle_epoch": 1, "graph_digest": strings.Repeat("a", 64), "resources": []any{}, "credentials": []any{}}
		} else {
			writes.Add(1)
		}
		io.WriteString(w, wire(out))
	}))
	defer cloud.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var diag bytes.Buffer
	r := runner{ctx: ctx, in: strings.NewReader("y\n"), errOut: &diag}
	_, team, err := buildEnvironment(ctx, dir, "local")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.dev(newClient(cloud.URL, "synthetic"), Options{Root: dir, API: cloud.URL}, object{"app": object{"id": app}, "environment": object{"id": env}}, team, nil)
		done <- err
	}()
	for i := 1; i <= 2; i++ {
		for writes.Load() < int32(i) {
			select {
			case err := <-done:
				t.Fatal("stopped early", err)
			case <-ctx.Done():
				t.Fatal("watch timeout")
			case <-time.After(25 * time.Millisecond):
			}
		}
		if i == 2 {
			console.Store(true)
		}
		writeFiles(t, dir, map[string]string{"environments/local/agents/help/instruction.md": fmt.Sprintf("edit-%d", i)})
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "Console") || writes.Load() != 2 {
		t.Fatal("overwrote a concurrent change", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "generated.ts")); err != nil {
		t.Fatal("missing generated types")
	}
}

func TestDevForwardAndDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const app = "app_0123456789ABCDEF"
	const env = "env_0123456789ABCDEF"
	const id = "rcv_0123456789ABCDEF"
	const user = "usr_0123456789ABCDEF"
	const ticket = "00000000-0000-0000-0000-000000000001"
	const input = `{"input":{"id":"42"}}`
	const output = `{"output":{"amount":1.1234567890123456789}}`
	var calls, finished, closed atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/tool" || string(data) != input || r.Header.Get("Aimount-Signature") != "t=1,v1=abc" || r.Header.Get("Authorization") != "" {
			t.Error("corrupt local request")
		}
		calls.Add(1)
		io.WriteString(w, output)
	}))
	defer local.Close()
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body object
		if r.Header.Get("Authorization") != "Bearer synthetic" || json.NewDecoder(r.Body).Decode(&body) != nil || strings.Contains(wire(body), local.URL) || len(str(body["proof"])) != 43 {
			t.Error("invalid receiver authority")
		}
		status := object{"app_id": app, "environment_id": env, "operator_id": user, "id": id, "tools": true, "events": true, "expires_at": time.Now().Add(time.Hour)}
		switch filepath.Base(r.URL.Path) {
		case "start":
			if wire(body["event_types"]) != `["run.failed"]` || strings.Contains(wire(body), "example.org") || strings.Contains(wire(body), "HOOK_URL") {
				t.Error("hosted destination or wrong Event selection")
			}
			status["state"] = "ready"
			io.WriteString(w, wire(status))
		case "connect":
			status["state"] = "active"
			io.WriteString(w, wire(status))
		case "poll":
			if calls.Load() > 0 {
				w.WriteHeader(204)
				return
			}
			io.WriteString(w, wire(object{"ticket": ticket, "body": base64.StdEncoding.EncodeToString([]byte(input)), "channel": "tools", "signature": "t=1,v1=abc", "deadline": time.Now().Add(4 * time.Second)}))
		case "finish":
			if body["ticket"] != ticket || body["status"] != float64(200) || body["body"] != base64.StdEncoding.EncodeToString([]byte(output)) {
				t.Error("wrong response")
			}
			finished.Add(1)
			w.WriteHeader(204)
			cancel()
		case "close":
			closed.Add(1)
			w.WriteHeader(204)
		default:
			t.Error("unexpected request")
			w.WriteHeader(400)
		}
	}))
	defer cloud.Close()
	var diag bytes.Buffer
	r := runner{ctx: ctx, errOut: &diag, in: strings.NewReader("y\n")}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"app.yaml": "tool_endpoint: {url: https://example.org/call}\nevent_endpoint: {var: HOOK_URL, events: [run.failed]}\n"})
	_, err := r.dev(newClient(cloud.URL, "synthetic"), Options{Root: dir, ForwardTo: local.URL + "/tool", EventsTo: local.URL + "/event", NoWatch: true}, object{"app": object{"id": app}, "environment": object{"id": env}}, nil, object{"principal": object{"user_id": user}, "authentication": object{"management": object{"resources": object{"webhook_endpoint": true, "user_data": true}}}})
	if calls.Load() != 1 || finished.Load() != 1 || closed.Load() != 1 || strings.Contains(diag.String(), "amount") || !strings.Contains(diag.String(), "Skipping hosted") {
		t.Fatal("wrong delivery", calls.Load(), finished.Load(), closed.Load(), err)
	}
}

func TestDevPersonalBootstrap(t *testing.T) {
	const app = "app_0123456789ABCDEF"
	const env = "env_0123456789ABCDEF"
	const key = "0000000000000001"
	const root = managementBase + "apps/" + app
	personal := object{"app_id": app, "id": env, "type": "personal", "slug": "mine"}
	var created, issued atomic.Int32
	value := "aim_runtime_" + key + "_" + strings.Repeat("A", 43)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","management":{"app":"write","resources":{"app_credentials":true,"agents":"write","models":"write","tools":"write","access":"write","storages":"read"}}}}`)
		case "GET " + managementBase + "organizations/org_0123456789ABCDEF":
			io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
		case "GET " + root:
			envs := []any{object{"type": "production", "slug": "production", "app_id": app, "id": "env_0000000000000002"}}
			if created.Load() > 0 {
				envs = append(envs, personal)
			}
			io.WriteString(w, wire(object{"id": app, "name": "Shop", "slug": "shop", "type": "assistant", "organization_id": "org_0123456789ABCDEF", "status": "active", "personal_enabled": true, "environments": envs}))
		case "GET " + root + "/environments/env_0000000000000002/local":
			io.WriteString(w, `{"resources":[{"kind":"model","slug":"chat"},{"kind":"tool","slug":"private"}]}`)
		case "POST " + root + "/environments":
			data, _ := io.ReadAll(r.Body)
			if !bytes.Contains(data, []byte(`"include_local":[{"kind":"model","slug":"chat"}]`)) || bytes.Contains(data, []byte("private")) {
				t.Error("wrong explicit Local selection")
			}
			if !strings.Contains(string(data), `"from_environment_id":"env_0000000000000002"`) {
				t.Error("snapshot source not selected")
			}
			if r.Header.Get("Idempotency-Key") == "" || !strings.Contains(string(data), `"type":"personal"`) || !strings.Contains(string(data), `"slug":"mine"`) {
				t.Error("unsafe creation")
			}
			created.Add(1)
			w.WriteHeader(201)
			io.WriteString(w, wire(personal))
		case "GET " + root + "/environments/" + env + "/keys":
			items := []any{}
			if issued.Load() > 0 {
				items = append(items, object{"id": key, "extra": "private-response"})
			}
			io.WriteString(w, wire(object{"environment_id": env, "items": items, "next_cursor": nil}))
		case "POST " + root + "/environments/" + env + "/keys":
			issued.Add(1)
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"id":%q,"token":%q,"environment_id":%q}`, key, value, env)
		default:
			t.Error("unexpected target", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"aimount.yaml": "dev:\n  env_file: .env.local\n", ".env.local": "OTHER=keep\r\nAIMOUNT_ASSISTANT_API_KEY= # backend\r\n"})
	run := func(input string, ok bool) {
		t.Helper()
		var diag bytes.Buffer
		r := runner{ctx: t.Context(), in: strings.NewReader(input), env: map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}, errOut: &diag}
		result, err := r.run(Options{Root: dir, Command: "dev", App: "id:" + app, API: server.URL, Output: "text"})
		if (err == nil) != ok || ok && obj(result.Value)["environment_id"] != env || strings.Contains(fmt.Sprint(err, diag.String(), result.Value), value) || strings.Contains(diag.String(), "private-response") {
			t.Fatal("wrong dev result", err)
		}
	}
	run("n\n", false)
	if created.Load() != 0 {
		t.Fatal("created without consent")
	}
	run("y\n1\ny\nn\nmine\ny\n", true)
	path := filepath.Join(dir, ".env.local")
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("OTHER=keep\r\nAIMOUNT_ASSISTANT_API_KEY= "+value+" # backend\r\n")) || !bytes.Contains(data, []byte("AIMOUNT_ASSISTANT_ENVIRONMENT_ID="+env)) {
		t.Fatal("missing dotenv entries or damaged contents")
	}
	run("", true)
	writeFiles(t, dir, map[string]string{"aimount.yaml": "environment: production"})
	run("y\n", false)
	writeFiles(t, dir, map[string]string{"aimount.yaml": "dev: {env_file: .env.local}", ".env.local": "AIMOUNT_ASSISTANT_ENVIRONMENT_ID=env_0000000000000002"})
	run("y\n", false)
	if created.Load() != 1 || issued.Load() != 1 {
		t.Fatal("repeated mutation")
	}
}
