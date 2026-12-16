package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExecutableModelKeyManagement(t *testing.T) {
	bin, home := buildBinary(t), t.TempDir()
	const project = "/v0/projects/prj_0123456789ABCDEF"
	const path = project + "/models/default/connections"
	const key = "synthetic-private-provider-key"
	type capture struct{ path, tag, key, body string }
	var mu sync.Mutex
	var writes []capture
	var tests int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing PAT")
		}
		switch r.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","model_credentials":true}}`)
		case project:
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example",`+testProjectOwner+`"status":"active","name":"Safe"}`)
		case path + "/status", project + "/models/id:mdl_0123456789ABCDEF/connections/status":
			w.Header().Set("ETag", `"reviewed"`)
			io.WriteString(w, `{"connections":[{"id":"nod_0123456789ABCDEF","slug":"primary","name":"Main","provider":"openai","model":"example","credential_mode":"api_key","configured":true,"revoked":false,"version":5,"previous_runs":2,"unknown":"synthetic-private-provider-key"},{"id":"nod_0123456789ABCDEG","slug":"fallback","name":"Fallback","provider":"openai","model":"example","credential_mode":"api_key","configured":true,"revoked":false,"version":2,"previous_runs":0}]}`)
		case path + "/primary/test":
			tests++
			data, _ := io.ReadAll(r.Body)
			if r.Header.Get("If-Match") != `"reviewed"` || r.Header.Get("Idempotency-Key") != "" {
				t.Error("wrong test headers")
			}
			if string(data) == `{"api_key":"failure"}` {
				w.WriteHeader(502)
				io.WriteString(w, `{"error":{"code":"synthetic_private_detail","message":"synthetic-private-provider-key"}}`)
				return
			}
			if string(data) != `{"api_key":"`+key+`"}` && string(data) != "{}" {
				t.Error("wrong test body")
			}
			io.WriteString(w, `{"ok":true}`)
		case path + "/primary/replace-key":
			data, _ := io.ReadAll(r.Body)
			item := capture{r.URL.Path, r.Header.Get("If-Match"), r.Header.Get("Idempotency-Key"), string(data)}
			if item.tag != `"reviewed"` || !strings.HasPrefix(item.key, "m2.") || item.body != `{"api_key":"`+key+`","expected_version":5}` {
				t.Error("replacement missing original preconditions or key")
			}
			writes = append(writes, item)
			if len(writes) <= 2 {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"code":"private"}}`)
				return
			}
			io.WriteString(w, `{"configuration_changed":false,"credentials_changed":true,"model_id":"mdl_0123456789ABCDEF","revision":1}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	env := isolatedEnv(home, "AIMOUNT_API_URL="+s.URL, "AIMOUNT_PROJECT=id:prj_0123456789ABCDEF", "AIMOUNT_ACCESS_TOKEN=synthetic", "NEW_KEY="+key, "BAD_KEY=failure")
	run := func(want bool, args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, bin, append([]string{"model", "--json"}, args...)...)
		c.Dir = home
		c.Env = env
		var diagnostics strings.Builder
		c.Stderr = &diagnostics
		out, err := c.Output()
		if strings.Contains(string(out)+diagnostics.String(), key) || strings.Contains(string(out), "synthetic_private_detail") {
			t.Fatal("secret or unsafe error reached output")
		}
		if (err == nil) != want || !json.Valid(out) {
			t.Fatalf("unexpected command outcome: %v %s", err, out)
		}
		return string(out)
	}
	run(true, "info", "id:mdl_0123456789ABCDEF")
	if !strings.Contains(run(true, "info", "default"), `"previous_runs":2`) {
		t.Fatal("missing count")
	}
	info := exec.CommandContext(ctx, bin, "model", "info", "default")
	info.Dir, info.Env = home, env
	summary, err := info.CombinedOutput()
	if err != nil || !strings.Contains(string(summary), "primary") || !strings.Contains(string(summary), "Configured") || !strings.Contains(string(summary), "2 active Runs") || strings.Contains(string(summary), key) {
		t.Error("model info did not safely summarize configuration and rotation", err)
	}
	run(false, "status", "default")
	run(false, "test", "default", "--yes")
	run(false, "test", "default", "--connection", "primary")
	run(true, "test", "default", "--connection", "primary", "-y")
	run(false, "replace-key", "default", "--connection", "primary", "--from-env", "MISSING", "--yes")
	run(false, "replace-key", "default", "--connection", "primary", "--from-env", "NEW_KEY")
	run(false, "replace-key", "default", "--connection", "primary", "--from-env", "BAD_KEY", "--test", "-y")
	run(false, "replace-key", "default", "--connection", "primary", "--from-env", "NEW_KEY", "--yes", key)
	if !strings.Contains(run(false, "replace-key", "default", "--connection", "primary", "--from-env", "NEW_KEY", "--yes"), "replacement_unknown") {
		t.Fatal("ambiguous outcome reported as definite")
	}
	mu.Lock()
	ok := tests == 2 && len(writes) == 1
	mu.Unlock()
	if !ok {
		t.Fatal("unapproved provider call, replacement or automatic retry")
	}
	c := ttyCommand(ctx, bin, "model", "replace-key", "default", "--connection", "primary", "--test")
	c.Dir = home
	c.Env = env
	stdin, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out := &processOutput{notify: make(chan struct{}, 1)}
	c.Stdout, c.Stderr = out, out
	if err = c.Start(); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{"New provider API key:", key}, {"Test the connection?", "y"}, {"Replace the saved provider key", "y"}, {"Retry the identical request/key/preconditions?", "y"}} {
		for !strings.Contains(out.String(), step[0]) {
			select {
			case <-out.notify:
			case <-ctx.Done():
				c.Wait()
				t.Fatal("missing prompt", step[0])
			}
		}
		if _, err = io.WriteString(stdin, step[1]+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	err = c.Wait()
	text := out.String()
	if strings.Contains(text, key) {
		t.Fatal("hidden input echoed")
	}
	if err != nil || !strings.Contains(text, "may incur charges") || !strings.Contains(text, "2 active Runs") {
		t.Fatalf("bad prompt flow: %v %s", err, text)
	}
	mu.Lock()
	defer mu.Unlock()
	if tests != 3 || len(writes) != 3 || writes[1] != writes[2] || writes[0].key == writes[1].key {
		t.Fatal("manual retry changed body, key or conditions, or repeated the test")
	}
}
