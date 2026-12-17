package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExecutableAppConnect(t *testing.T) {
	bin := buildBinary(t)
	const project = "prj_0123456789ABCDEF"
	const app = "app_0123456789ABCDEF"
	const base = "/v0/projects/" + project
	const keys = base + "/apps/" + app + "/runtime-credentials"
	const hooks = base + "/apps/" + app + "/tool-secrets"
	const id = "0000000000000002"
	const meta = `"created_at":"2026-11-01T00:00:00Z","id":"` + id + `","name":"Production backend"`
	key := "aim_runtime_" + id + "_" + strings.Repeat("A", 43)
	hook := "whsec_" + strings.Repeat("B", 42) + "A"
	home := t.TempDir()
	path := filepath.Join(home, ".env.local")
	var apiPosts, webhookPosts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-PAT" {
			t.Error("unexpected authorization source")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","app_credentials":true}}`)
		case "GET " + base:
			io.WriteString(w, `{"id":"`+project+`","slug":"example","name":"Example",`+testProjectOwner+`"status":"active"}`)
		case "GET " + base + "/stack/bindings":
			io.WriteString(w, `{"version":1,"bindings":[{"kind":"app","slug":"store","id":"`+app+`"}]}`)
		case "POST " + keys:
			apiPosts.Add(1)
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"name":"Production backend","scopes":["quotas:write"]}` {
				t.Error("missing requested key privilege")
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"credential":{`+meta+`,"app_id":"`+app+`","scopes":["quotas:write"]},"token":"`+key+`"}`)
		case "POST " + hooks:
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"name":"Production backend"}` {
				t.Error("key scope sent to webhook endpoint")
			}
			if webhookPosts.Add(1) == 1 {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"code":"unavailable","message":"`+hook+`"}}`)
				return
			}
			w.WriteHeader(201)
			io.WriteString(w, `{`+meta+`,"secret":"`+hook+`"}`)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	write := func(data string) {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(code string, flags ...string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		args := []string{"app", "connect", "id:" + app, "--api-url", s.URL, "--project", "id:" + project, "--json", "-o", path}
		cmd := exec.CommandContext(ctx, bin, append(args, flags...)...)
		cmd.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic-PAT", "CI=true")
		raw, err := cmd.CombinedOutput()
		for _, v := range []string{key, hook, "synthetic-PAT", "unrelated-private"} {
			if bytes.Contains(raw, []byte(v)) {
				t.Fatal("secret in CLI output")
			}
		}
		var envelope struct {
			Command string
			Result  map[string]any
			Error   struct {
				Code    string
				Details map[string]any
			}
		}
		if json.Unmarshal(raw, &envelope) != nil || envelope.Command != "app connect" || envelope.Error.Code != code || (err != nil) != (code != "") {
			t.Fatalf("unexpected result %s: %v", raw, err)
		}
		if code != "" {
			return envelope.Error.Details
		}
		return envelope.Result
	}
	write("AIMOUNT_APP_ID=wrong\n")
	run("dotenv_app_mismatch", "--yes")
	const before = "# Keep\nOTHER=unrelated-private\nAIMOUNT_APP_ID=\nAIMOUNT_API_KEY=\n"
	write(before)
	run("command_invalid", "--yes")
	run("confirmation_required", "--name", "Production backend")
	if apiPosts.Load() != 0 || webhookPosts.Load() != 0 {
		t.Fatal("issued without confirmation or complete inputs")
	}
	// Exercise actual TTY name input, optional webhook decline and default-no approval.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := ttyCommand(ctx, bin, "app", "connect", "store", "--api-url", s.URL, "--project", "id:"+project, "--out", path)
	cmd.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic-PAT")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	text := &processOutput{notify: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = text, text
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ prompt, answer string }{{"Name for the App API key", "Production backend"}, {"Also configure webhook signing?", "n"}, {"AIMOUNT_API_KEY", ""}} {
		for !strings.Contains(text.String(), step.prompt) {
			select {
			case <-text.notify:
			case <-ctx.Done():
				_ = cmd.Wait()
				t.Fatal("TTY prompt missing", step.prompt)
			}
		}
		if !strings.Contains(text.String(), s.URL) || !strings.Contains(text.String(), "Example (example)") || !strings.Contains(text.String(), "Acme (acme)") || !strings.Contains(text.String(), "File: "+path) {
			cancel()
			_ = cmd.Wait()
			t.Fatal("missing connect target before prompt")
		}
		if _, err := io.WriteString(input, step.answer+"\n"); err != nil {
			cancel()
			_ = cmd.Wait()
			t.Fatal(err)
		}
	}
	_ = cmd.Wait()
	_ = input.Close()
	if !strings.Contains(text.String(), "Cancelled") || strings.Contains(text.String(), "unrelated-private") || apiPosts.Load() != 0 || webhookPosts.Load() != 0 {
		t.Fatal("TTY cancellation did not stop safely")
	}
	flags := []string{"--name", "Production backend", "--webhook-name", "Production backend", "--quotas-write", "-y"}
	partial := run("credential_create_unknown", flags...)
	if partial["api_key_id"] != id || partial["api_key_scopes"] == nil || partial["delivery"] != "file" || apiPosts.Load() != 1 || webhookPosts.Load() != 1 {
		t.Fatal("partial result was not reconciled")
	}
	want := strings.Replace(strings.Replace(before, "ID=", "ID="+app, 1), "KEY=", "KEY="+key, 1)
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatal("did not preserve partial settings")
	}
	checkSettings := func(webhook string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, "app", "connect", "store", "--api-url", s.URL, "--project", "id:"+project, "--out", path)
		cmd.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic-PAT", "CI=true")
		raw, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(raw, []byte("App ID: matches")) || !bytes.Contains(raw, []byte("API key: already set")) || !bytes.Contains(raw, []byte("Webhook signing secret: "+webhook)) {
			t.Fatal("missing settings summary", err)
		}
		if bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(hook)) || bytes.Contains(raw, []byte("unrelated-private")) {
			t.Fatal("summary exposed a saved value")
		}
	}
	checkSettings("not configured")
	run("", "-y", "--webhook-name", "Production backend")
	checkSettings("already set")
	info, err := os.Stat(path)
	if err != nil || info.Mode() != 0600 {
		t.Fatal("not a private file")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != want+"AIMOUNT_WEBHOOK_SECRET="+hook+"\n" {
		t.Fatal("did not complete existing settings")
	}
	if run("", flags...)["changed"] != false || apiPosts.Load() != 1 || webhookPosts.Load() != 2 {
		t.Fatal("reissued or rewrote settings")
	}
	if after, err := os.Stat(path); err != nil || !os.SameFile(info, after) {
		t.Fatal("replaced complete file")
	}
}
