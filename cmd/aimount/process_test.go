package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testAppPath = "/v1/management/apps/app_0123456789ABCDEF"
const testStackPath = testAppPath + "/environments/env_0123456789ABCDEF/stack"
const testStackIDs = `"app_id":"app_0123456789ABCDEF","environment_id":"env_0123456789ABCDEF","endpoints_hidden":false`
const testStackExport = `{"version":1,` + testStackIDs + `,"graph":{"models":{},"tools":{},"agents":{},"storages":{"product":{"name":"Product","enabled":true,"future_secret":"never-output"}}}}`
const testStackReview = `"read_set":{"environment_id":"env_0123456789ABCDEF","membership_incarnation":"00000000-0000-4000-8000-000000000001","membership_version":1,"membership_access_epoch":0,"app_lifecycle_epoch":2,"graph_digest":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","credentials":[],"future_secret":"synthetic-private","resources":`

func stackTarget(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/v0/auth/identity":
		io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
	case testAppPath:
		io.WriteString(w, `{"id":"app_0123456789ABCDEF","name":"Shop","slug":"shop","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
	case "/v1/management/organizations/org_0123456789ABCDEF":
		io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
	case testAppPath + "/environments/resolve":
		io.WriteString(w, `{"app_id":"app_0123456789ABCDEF","id":"env_0123456789ABCDEF","slug":"production","type":"production"}`)
	default:
		return false
	}
	return true
}
func stackStorage(t *testing.T, root string) string {
	t.Helper()
	p := filepath.Join(root, "storages", "product.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("version: 1\nkind: storage\nslug: product\nspec: {name: Product}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExecutableEnvelopesAndNoRuntime(t *testing.T) {
	bin := buildBinary(t)
	for _, tc := range []struct {
		args []string
		code int
		ok   bool
	}{{[]string{"help", "--json"}, 0, true}, {[]string{"status", "--json"}, 1, false}, {[]string{"plan", "--unsupported", "--json"}, 1, false}, {[]string{"unlink", "--json", "--dir", t.TempDir()}, 0, true}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c := exec.CommandContext(ctx, bin, tc.args...)
		c.Env = []string{"HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir(), "PATH=/nonexistent"}
		out, e := c.Output()
		cancel()
		code := 0
		if e != nil {
			if ee, ok := e.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatal(e)
			}
		}
		var v map[string]any
		if e := json.Unmarshal(out, &v); e != nil {
			t.Fatalf("not JSON: %s", out)
		}
		if code != tc.code || v["ok"] != tc.ok || v["version"] != float64(1) {
			t.Fatal(tc, code, v)
		}
	}
	if _, e := os.Stat(bin); e != nil {
		t.Fatal(e)
	}
}

func buildBinary(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("AIMOUNT_TEST_APP_CLI"); bin != "" {
		if !filepath.IsAbs(bin) {
			t.Fatal("AIMOUNT_TEST_APP_CLI must be absolute")
		}
		return bin
	}
	bin := filepath.Join(t.TempDir(), "aimount")
	if out, e := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); e != nil {
		t.Fatalf("build: %s %v", out, e)
	}
	return bin
}

func TestExecutableUsesExplicitCandidateWithoutCompiler(t *testing.T) {
	if os.Getenv("AIMOUNT_TEST_CANDIDATE_HELPER") == "1" {
		bin := buildBinary(t)
		out, err := exec.Command(bin, "--help").CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("Usage:")) {
			t.Fatalf("candidate failed: %v %s", err, out)
		}
		return
	}
	bin := buildBinary(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestExecutableUsesExplicitCandidateWithoutCompiler$")
	cmd.Env = isolatedEnv(t.TempDir(), "PATH=/nonexistent", "AIMOUNT_TEST_CANDIDATE_HELPER=1", "AIMOUNT_TEST_APP_CLI="+bin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("external candidate required compiler: %v %s", err, out)
	}
}

func TestExecutablePlannerErrorsPreserveExitCategories(t *testing.T) {
	bin := buildBinary(t)
	for _, command := range []string{"plan", "apply"} {
		for _, tc := range []struct {
			code         string
			status, exit int
		}{
			{"stack_prune_required", http.StatusConflict, 1},
			{"stack_read_set_conflict", http.StatusConflict, 2},
			{"stack_credential_conflict", http.StatusPreconditionFailed, 2},
		} {
			t.Run(command+"/"+tc.code, func(t *testing.T) {
				home := t.TempDir()
				root := filepath.Join(home, "stack")
				stackStorage(t, root)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stackTarget(w, r) {
						return
					}
					switch r.URL.Path {
					case testStackPath + "/plan":
						w.WriteHeader(tc.status)
						json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": tc.code}})
					default:
						t.Errorf("unexpected request %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, bin, command, "--dir", root, "--api-url", server.URL, "--app", "id:app_0123456789ABCDEF", "--json")
				cmd.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic")
				out, err := cmd.Output()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != tc.exit {
					t.Fatalf("wrong planner error exit: %v output=%s want=%d", err, out, tc.exit)
				}
				var result struct {
					OK    bool `json:"ok"`
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(out, &result); err != nil || result.OK || result.Error.Code != tc.code {
					t.Fatalf("wrong error envelope: %s", out)
				}
			})
		}
	}
}

func TestExecutableVersionOffline(t *testing.T) {
	bin := buildBinary(t)
	home := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(home, "aimount")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=/nonexistent", "AIMOUNT_API_URL=", "AIMOUNT_ACCESS_TOKEN="}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() != 0 {
			t.Fatalf("%v: %v, stderr=%q", args, err, &stderr)
		}
		return string(out)
	}
	var response struct {
		Version int
		Command string
		OK      bool
		Result  struct{ Version string }
	}
	if err := json.Unmarshal([]byte(run("--version", "--json")), &response); err != nil || response.Version != 1 || response.Command != "version" || !response.OK || response.Result.Version == "" {
		t.Fatalf("invalid version envelope: %+v, %v", response, err)
	}
	for _, arg := range []string{"-v", "--version"} {
		if got := run(arg); got != "aimount "+response.Result.Version+"\n" {
			t.Errorf("%s: %q", arg, got)
		}
	}
}

func TestExecutableStandardHelp(t *testing.T) {
	bin := buildBinary(t)
	for _, args := range [][]string{nil, {"auth"}, {"auth", "-h"}, {"--help"}, {"help", "apply"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/nonexistent", "AIMOUNT_API_URL="}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		cancel()
		if err != nil || stderr.Len() != 0 || !bytes.Contains(out, []byte("Usage:")) {
			t.Fatalf("args=%v err=%v stdout=%s stderr=%s", args, err, out, &stderr)
		}
	}
}

func TestExecutableCompletionDoesNotExposeArguments(t *testing.T) {
	bin := buildBinary(t)
	for _, args := range [][]string{
		{"__complete", "--api-url=https://synthetic-private.example.test", "auth", ""},
		{"__complete", "auth", "--dir", "synthetic-private", ""},
		{"__complete", "--json", "auth", ""},
		{"--json", "__complete", "auth", ""},
		{"__completeNoDesc", "auth", ""},
		{"__complete", "--unsupported=synthetic-private\x1b[31m", "auth", ""},
		{"__complete", "auth", "--output=synthetic-private", ""},
		{"__complete", "auth", "--api-url", ""},
		{"__complete", "auth", "--dir=a", "--dir=b", ""},
		{"__complete", "auth", "--json", "--unsupported=synthetic-private", ""},
		{"__complete", "auth", "--json", "--dir=a", "--dir=b", ""},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		home := t.TempDir()
		debug := filepath.Join(home, "completion-debug")
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = isolatedEnv(home, "BASH_COMP_DEBUG_FILE="+debug, "AIMOUNT_API_URL=")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		cancel()
		text := string(out)
		if err != nil || stderr.Len() != 0 || strings.ContainsAny(text, "\x1b\x9b") || strings.Contains(text, "synthetic-private") || strings.HasPrefix(text, "{") {
			t.Fatalf("args=%q err=%v stdout=%q stderr=%q", args, err, out, &stderr)
		}
		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		if _, err := strconv.Atoi(strings.TrimPrefix(lines[len(lines)-1], ":")); err != nil {
			t.Fatalf("missing final completion directive: %q", out)
		}
		if args[1] == "--api-url=https://synthetic-private.example.test" && !strings.Contains(text, "login\t") {
			t.Fatalf("completed flag blocks subcommand completion: %q", out)
		}
		if len(args) > 3 && args[2] == "--json" && text != ":1\n" {
			t.Fatalf("invalid hidden completion must remain a raw error directive: %q", out)
		}
		if data, err := os.ReadFile(debug); err == nil && (bytes.Contains(data, []byte("synthetic-private")) || bytes.ContainsRune(data, '\x1b')) {
			t.Fatalf("completion debug file disclosed arguments: %q", data)
		}
	}
}
func ttyCommand(ctx context.Context, bin string, args ...string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		return exec.CommandContext(ctx, "/usr/bin/script", append([]string{"-q", "-F", "/dev/null", bin}, args...)...)
	}
	parts := []string{bin}
	parts = append(parts, args...)
	for i, p := range parts {
		parts[i] = "'" + strings.ReplaceAll(p, "'", "'\\''") + "'"
	}
	return exec.CommandContext(ctx, "/usr/bin/script", "-qefc", strings.Join(parts, " "), "/dev/null")
}
func isolatedEnv(home string, extra ...string) []string {
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "PATH=" + os.Getenv("PATH")}
	for _, v := range extra {
		if strings.HasPrefix(v, "PATH=") {
			env[2] = v
		} else {
			env = append(env, v)
		}
	}
	return env
}

func TestExecutableApplyRequireEmptyReviewsThenUsesCAS(t *testing.T) {
	bin := buildBinary(t)
	home := t.TempDir()
	stackStorage(t, home)
	for _, tc := range []struct {
		name, extra, resources string
		allowed                bool
	}{
		{"empty", `,"empty":true`, "[]", true}, {"missing", "", "[]", false}, {"nonempty", `,"empty":false`, "[]", false},
		{"hidden", `,"empty":true`, "[]", false}, {"resource", `,"empty":true`, `[{"kind":"storage","id":"sto_0123456789ABCDEF","slug":"manual","etag":"v1"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var plans, writes atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stackTarget(w, r) {
					return
				}
				const result = `{` + testStackIDs + `,"changed":true,"retained":[],"changes":[{"kind":"storage","slug":"product","operation":"create"}]`
				switch r.URL.Path {
				case testStackPath + "/plan":
					plans.Add(1)
					out := result + tc.extra + `,` + testStackReview + tc.resources + `}}`
					if tc.name == "hidden" {
						out = strings.Replace(out, `"endpoints_hidden":false`, `"endpoints_hidden":true`, 1)
					}
					io.WriteString(w, out)
				case testStackPath + "/apply":
					writes.Add(1)
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), `"app_lifecycle_epoch":2`) || !strings.HasPrefix(r.Header.Get("Idempotency-Key"), "s1.") {
						t.Error("missing reviewed version or operation key")
					}
					io.WriteString(w, result+`}`)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			c := exec.CommandContext(t.Context(), bin, "apply", "--require-empty", "--yes", "--dir", home, "--api-url", s.URL, "--app", "id:app_0123456789ABCDEF", "--json")
			c.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic")
			out, err := c.CombinedOutput()
			if plans.Load() != 1 || tc.allowed != (err == nil) || tc.allowed != (writes.Load() == 1) || !tc.allowed && !strings.Contains(string(out), "not_empty") {
				t.Fatal(err, string(out), plans.Load(), writes.Load())
			}
		})
	}
}
func TestExecutableLinkPicker(t *testing.T) {
	bin, home := buildBinary(t), t.TempDir()
	const acme = `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`
	const studio = `{"id":"org_0123456789ABCDEG","slug":"studio","name":"Studio"}`
	const id = "app_0123456789ABCDEG"
	const first = `{"id":"app_0123456789ABCDEF","organization_id":"org_0123456789ABCDEF","type":"assistant","slug":"store","name":"My Store","status":"active"}`
	const second = `{"id":"` + id + `","organization_id":"org_0123456789ABCDEG","type":"assistant","slug":"store","name":"Online Store","status":"active"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","app_create":true}}`)
		case "GET /v1/management/organizations":
			io.WriteString(w, `{"items":[`+acme+`,`+studio+`],"next_cursor":null}`)
		case "GET /v1/management/organizations/org_0123456789ABCDEF/apps":
			io.WriteString(w, `{"items":[`+first+`],"next_cursor":null}`)
		case "GET /v1/management/organizations/org_0123456789ABCDEG/apps":
			io.WriteString(w, `{"items":[`+second+`],"next_cursor":null}`)
		case "GET /v1/management/organizations/org_0123456789ABCDEG":
			io.WriteString(w, studio)
		case "GET /v1/management/apps/" + id:
			io.WriteString(w, second)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	env := isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic", "AIMOUNT_API_URL="+server.URL, "TERM=xterm")
	for _, tc := range []struct{ name, keys string }{
		{"cancel", "\x1b"}, {"interrupt", "\x03"}, {"search", "stu"},
		{"no matches", "missing\n"}, {"arrows", "\x1b[A\x1b[A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cmd := ttyCommand(ctx, bin, "link")
			cmd.Dir, cmd.Env = root, env
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			out := &processOutput{notify: make(chan struct{}, 1)}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitFor := func(prompt string) {
				t.Helper()
				for !strings.Contains(out.String(), prompt) {
					select {
					case <-out.notify:
					case <-ctx.Done():
						cmd.Wait()
						t.Fatal("missing picker prompt", prompt, out.String())
					}
				}
			}
			waitFor("+ Create App")
			io.WriteString(in, tc.keys)
			binding := filepath.Join(root, ".aimount", "app.json")
			switch tc.name {
			case "arrows":
				waitFor("❯ + Create App")
				waitFor("❯   store  Online Store")
				io.WriteString(in, "\n")
			case "search":
				waitFor("Search: stu")
				waitFor("❯   store  Online Store")
				if _, err := os.Stat(binding); !os.IsNotExist(err) {
					t.Error("filtering wrote a binding before Enter")
				}
				io.WriteString(in, "\n")
			case "no matches":
				waitFor("No matches")
				io.WriteString(in, "\x1b")
			}
			err = cmd.Wait()
			data, readErr := os.ReadFile(binding)
			if tc.name == "cancel" || tc.name == "interrupt" || tc.name == "no matches" {
				if !os.IsNotExist(readErr) || !strings.Contains(out.String(), "cancelled") || strings.Contains(out.String(), "App name:") {
					t.Fatal("expected cancellation", err, out.String())
				}
			} else {
				var saved map[string]string
				if err != nil || readErr != nil || json.Unmarshal(data, &saved) != nil || len(saved) != 2 || saved["app_id"] != id || saved["api_url"] != server.URL {
					t.Fatal("wrong selection", err, readErr, out.String())
				}
			}
		})
	}
}

func TestExecutableLinkCreateExactRetry(t *testing.T) {
	bin := buildBinary(t)
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const org = "org_0123456789ABCDEF"
	const id = "app_0123456789ABCDEF"
	const app = `{"id":"` + id + `","organization_id":"` + org + `","type":"assistant","slug":"store","name":"My Store","status":"active","unknown":"private-field"}`
	type attempt struct{ body, key string }
	var attempts []attempt
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","app_create":true}}`)
		case "GET /v1/management/organizations":
			io.WriteString(w, `{"items":[{"id":"`+org+`","slug":"acme","name":"Acme","role":"owner"}],"next_cursor":null}`)
		case "GET /v1/management/organizations/" + org:
			io.WriteString(w, `{"id":"`+org+`","slug":"acme","name":"Acme","role":"owner"}`)
		case "GET /v1/management/organizations/" + org + "/apps":
			io.WriteString(w, `{"items":[],"next_cursor":null}`)
		case "POST /v1/management/organizations/" + org + "/apps":
			body, _ := io.ReadAll(r.Body)
			attempts = append(attempts, attempt{string(body), r.Header.Get("Idempotency-Key")})
			if len(attempts) == 1 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"app_id":"`+id+`","production_id":"env_0123456789ABCDEF"}`)
		case "GET /v1/management/apps/" + id:
			io.WriteString(w, app)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	env := isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic", "AIMOUNT_API_URL="+server.URL)
	cmd := ttyCommand(ctx, bin, "link")
	cmd.Dir, cmd.Env = home, env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out := &processOutput{notify: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	binding := filepath.Join(home, ".aimount", "app.json")
	for _, step := range []struct{ prompt, answer string }{{"Create your first App? [y/N]", "y"}, {"App name", "My Store"}, {"App slug", "store"}, {"Retry the identical request", "y"}} {
		for !strings.Contains(out.String(), step.prompt) {
			select {
			case <-out.notify:
			case <-ctx.Done():
				cmd.Wait()
				t.Fatal("missing prompt", step.prompt, out.String())
			}
		}
		if _, err := os.Stat(binding); !os.IsNotExist(err) {
			t.Error("binding published before confirmed creation")
		}
		io.WriteString(in, step.answer+"\n")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err, out.String())
	}
	server.Close()
	data, err := os.ReadFile(binding)
	if err != nil || strings.TrimSpace(string(data)) != `{"api_url":"`+server.URL+`","app_id":"`+id+`"}` || len(attempts) != 2 || attempts[0] != attempts[1] || attempts[0].key == "" || attempts[0].body != `{"name":"My Store","slug":"store"}` || strings.Contains(out.String(), "private-field") || strings.Contains(out.String(), id) || strings.Contains(out.String(), "Choose Organization") {
		t.Fatal("creation did not preserve request and binding", err, out.String())
	}
}

func TestExecutableManualExactApplyRetry(t *testing.T) {
	bin := buildBinary(t)
	home := t.TempDir()
	root := filepath.Join(home, "stack")
	appPath := stackStorage(t, root)
	plans := 0
	type captured struct{ path, body, key string }
	writes := []captured{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stackTarget(w, r) {
			return
		}
		switch r.URL.Path {
		case testStackPath + "/plan":
			plans++
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `"name":"Product"`) {
				t.Error("missing Storage")
			}
			io.WriteString(w, `{`+testStackIDs+`,"changed":true,"retained":[],"changes":[{"kind":"storage","slug":"product","operation":"update","before":{"name":"Saved"},"after":{"name":"Product"}}],`+testStackReview+`[{"kind":"storage","slug":"product","id":"sto_0123456789ABCDEF","etag":"original-etag"}]}}`)
		case testStackPath + "/apply":
			b, _ := io.ReadAll(r.Body)
			writes = append(writes, captured{r.URL.Path, string(b), r.Header.Get("Idempotency-Key")})
			if len(writes) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"code":"service_unavailable"}}`)
			} else {
				io.WriteString(w, `{`+testStackIDs+`,"changed":true,"retained":[],"changes":[{"kind":"storage","slug":"product","operation":"update"}]}`)
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := ttyCommand(ctx, bin, "apply", "--yes", "--dir", root, "--api-url", s.URL, "--app", "id:app_0123456789ABCDEF")
	c.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic")
	stdin, e := c.StdinPipe()
	if e != nil {
		t.Fatal(e)
	}
	output := &processOutput{notify: make(chan struct{}, 1)}
	c.Stdout = output
	c.Stderr = output
	if e := c.Start(); e != nil {
		t.Fatal(e)
	}
	for !strings.Contains(output.String(), "Retry the identical request/key/preconditions?") {
		select {
		case <-output.notify:
		case <-ctx.Done():
			c.Wait()
			t.Fatal("retry prompt unavailable", output.String())
		}
	}
	if err := os.WriteFile(appPath, []byte("not the approved graph\n"), 0600); err != nil {
		t.Fatal(err)
	}
	io.WriteString(stdin, "y\n")
	if e := c.Wait(); e != nil {
		t.Fatalf("manual retry failed: %v %s", e, output.String())
	}
	stdin.Close()
	if plans != 1 || len(writes) != 2 || writes[0] != writes[1] || !strings.Contains(writes[0].body, `"membership_incarnation":"00000000-0000-4000-8000-000000000001"`) || strings.Contains(writes[0].body, "synthetic-private") || strings.Contains(output.String(), "synthetic-private") {
		t.Fatal("original operation not retained", plans, len(writes))
	}
	if !strings.Contains(writes[0].body, `"name":"Product"`) || !strings.Contains(writes[0].body, `"etag":"original-etag"`) || !strings.Contains(output.String(), "Name: Saved → Product") || !strings.HasPrefix(writes[0].key, "s1.") {
		t.Fatal("App graph/read-set/review not retained")
	}
}

func TestExecutablePullInsideRootKeepsParentShell(t *testing.T) {
	bin := buildBinary(t)
	home := t.TempDir()
	root := filepath.Join(home, "stack")
	os.Mkdir(root, 0700)
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("untouched"), 0600)
	before, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stackTarget(w, r) {
			return
		}
		switch r.URL.Path {
		case testStackPath:
			io.WriteString(w, testStackExport)
		case testStackPath + "/plan":
			io.WriteString(w, `{`+testStackIDs+`,"changed":false,"retained":[],"changes":[],`+testStackReview+`[]}}`)
		default:
			t.Error("unexpected Stack read")
		}
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-ec", `"$1" link --app id:app_0123456789ABCDEF; "$1" pull; test -f storages/product.yaml; "$1" plan; "$1" apply; "$1" pull --yes; "$1" plan; test -f storages/product.yaml; test "$(cat notes.txt)" = untouched`, "--", bin)
	c.Dir = root
	c.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic", "AIMOUNT_API_URL="+s.URL)
	out, e := c.CombinedOutput()
	if e != nil {
		t.Fatal(e, string(out))
	}
	after, err := os.Stat(root)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("parent shell root changed", err)
	}
	b, e := os.ReadFile(filepath.Join(root, "notes.txt"))
	if e != nil || string(b) != "untouched" {
		t.Fatal("root altered")
	}
}

func TestExecutableAppPullAtomicPublication(t *testing.T) {
	bin := buildBinary(t)
	for _, mode := range []string{"canonical", "managed-symlink", "local-edit", "managed-edit", "malformed-managed-yaml", "bad-schema", "foreign-environment"} {
		t.Run(mode, func(t *testing.T) {
			publish := mode == "canonical" || mode == "local-edit"
			home := t.TempDir()
			root := filepath.Join(home, "stack")
			if err := os.MkdirAll(filepath.Join(root, "storages/examples"), 0750); err != nil {
				t.Fatal(err)
			}
			original := "version: 1\nkind: storage\nslug: old\nspec: {name: Old}\n"
			if mode == "malformed-managed-yaml" {
				original = "["
			}
			if err := os.WriteFile(filepath.Join(root, "storages/old.yaml"), []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			for path, contents := range map[string]string{"notes.txt": "unmanaged\n", "storages/examples/deeper.yaml": "unmanaged example\n", "storages/ignored.yml": "unmanaged extension\n"} {
				if err := os.WriteFile(filepath.Join(root, path), []byte(contents), 0640); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("notes.txt", filepath.Join(root, "relative-link")); err != nil {
				t.Fatal(err)
			}
			if mode == "managed-symlink" {
				if err := os.Symlink("old.yaml", filepath.Join(root, "storages/product.yaml")); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stackTarget(w, r) {
					return
				}
				switch r.URL.Path {
				case testStackPath:
					response := testStackExport
					if mode == "bad-schema" {
						response = strings.Replace(response, `"tools":{}`, `"tools":{"lookup":{"enabled":true,"name":"Lookup","description":"Check","timeout_seconds":10,"input_schema":{"type":"object","pattern":"(?=never-output)"},"output_schema":{}}}`, 1)
					}
					if mode == "foreign-environment" {
						response = strings.Replace(response, "env_0123456789ABCDEF", "env_0123456789ABCDEG", 1)
					}
					if mode == "managed-edit" {
						if err := os.WriteFile(filepath.Join(root, "storages/old.yaml"), []byte(original+"# edit\n"), 0600); err != nil {
							t.Error(err)
						}
					}
					if mode == "local-edit" {
						if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("edited during pull\n"), 0640); err != nil {
							t.Error(err)
						}
					}
					io.WriteString(w, response)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, bin, "pull", "--yes", "--dir", root, "--api-url", s.URL, "--app", "id:app_0123456789ABCDEF", "--json")
			c.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic")
			out, err := c.CombinedOutput()
			if mode == "managed-edit" {
				original += "# edit\n"
			}
			if publish && err != nil || !publish && err == nil || strings.Contains(string(out), "never-output") {
				t.Fatal("wrong atomic pull outcome", err, string(out))
			}
			after, err := os.Stat(root)
			if err != nil || !os.SameFile(before, after) {
				t.Fatal("root inode changed", err)
			}
			if publish {
				data, err := os.ReadFile(filepath.Join(root, "storages/product.yaml"))
				if err != nil || !strings.Contains(string(data), "slug: product") || !strings.Contains(string(data), "name: Product") || strings.Contains(string(data), "never-output") {
					t.Fatal("wrong Storage", err, string(data))
				}
				if _, err := os.Stat(filepath.Join(root, "storages/old.yaml")); !os.IsNotExist(err) {
					t.Fatal("old managed Storage retained", err)
				}
			} else if data, err := os.ReadFile(filepath.Join(root, "storages/old.yaml")); err != nil || string(data) != original {
				t.Fatal("failed pull lost original Storage", err)
			}
			notes := "unmanaged\n"
			if mode == "local-edit" {
				notes = "edited during pull\n"
			}
			for path, contents := range map[string]string{"notes.txt": notes, "storages/examples/deeper.yaml": "unmanaged example\n", "storages/ignored.yml": "unmanaged extension\n"} {
				data, err := os.ReadFile(filepath.Join(root, path))
				if err != nil || string(data) != contents {
					t.Fatal("unmanaged path changed", path, err)
				}
			}
			if link, err := os.Readlink(filepath.Join(root, "relative-link")); err != nil || link != "notes.txt" {
				t.Fatal("unmanaged symlink changed", err)
			}
			if info, err := os.Stat(filepath.Join(root, "notes.txt")); err != nil || info.Mode().Perm() != 0640 {
				t.Fatal("unmanaged mode changed", err)
			}
		})
	}
}

func TestExecutableLogoutSelfRevocation(t *testing.T) {
	bin := buildBinary(t)
	for _, scenario := range []string{"revoked", "unknown", "missing", "race"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "config", "aimount")
			if runtime.GOOS == "darwin" {
				dir = filepath.Join(home, "Library/Application Support/aimount")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "auth.json")
			saved := "aim_pat_0123456789ABCDEF_" + strings.Repeat("A", 43)
			var calls atomic.Int32
			save := func(api, token string) {
				raw, _ := json.Marshal(map[string]any{"tokens": map[string]string{api: token}})
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Error(err)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "DELETE" || r.URL.RequestURI() != "/v1/management/tokens/current" || r.Header.Get("Authorization") != "Bearer "+saved {
					t.Error("wrong logout authority")
				}
				if scenario == "unknown" {
					w.WriteHeader(503)
					return
				}
				if scenario == "race" {
					save("http://"+r.Host, "other-login")
				}
				w.WriteHeader(204)
			}))
			defer srv.Close()
			if scenario != "missing" {
				save(srv.URL, saved)
			}
			c := exec.CommandContext(t.Context(), bin, "auth", "logout", "--api-url", srv.URL, "--json")
			c.Env = append(isolatedEnv(home), "AIMOUNT_ACCESS_TOKEN=override-secret")
			out, err := c.CombinedOutput()
			if (err != nil) != (scenario == "race" || scenario == "unknown") || bytes.Contains(out, []byte(saved)) || bytes.Contains(out, []byte("override-secret")) {
				t.Fatal("wrong logout outcome", scenario, err)
			}
			after, e := os.ReadFile(path)
			if scenario == "missing" {
				if !os.IsNotExist(e) || calls.Load() != 0 {
					t.Fatal("logout wrote without session")
				}
				return
			}
			if e != nil || calls.Load() != 1 || bytes.Contains(after, []byte(saved)) || bytes.Contains(after, []byte("other-login")) != (scenario == "race") {
				t.Fatal("wrong local session", scenario, calls.Load())
			}
			if scenario == "unknown" && !bytes.Contains(out, []byte("revocation_unconfirmed")) {
				t.Fatal("missing recovery warning")
			}
		})
	}
}

func TestExecutableLogoutCanonicalHostPreservesForeignPAT(t *testing.T) {
	bin := buildBinary(t)
	for _, tc := range [][2]string{{"https://[0:0:0:0:0:0:0:1]", "https://[::1]"}, {"https://[2001:0db8:0:0:0:0:0:1]", "https://[2001:db8::1]"}, {"https://%65xample.com", "https://example.com"}, {"https://%62%C3%BCcher.example", "https://xn--bcher-kva.example"}, {"http://127.1", "http://127.0.0.1"}, {"https://0177.0.0.1", "https://127.0.0.1"}} {
		for _, selection := range []string{"flag", "env"} {
			t.Run(selection+"/"+tc[1], func(t *testing.T) {
				home := t.TempDir()
				dir := filepath.Join(home, "config", "aimount")
				if runtime.GOOS == "darwin" {
					dir = filepath.Join(home, "Library/Application Support/aimount")
				}
				if e := os.MkdirAll(dir, 0700); e != nil {
					t.Fatal(e)
				}
				before := map[string]any{"tokens": map[string]string{tc[1]: "selected-synthetic-PAT", "https://foreign.example": "foreign-synthetic-PAT"}}
				data, e := json.Marshal(before)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filepath.Join(dir, "auth.json"), data, 0600); e != nil {
					t.Fatal(e)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				args := []string{"auth", "logout", "--json"}
				env := isolatedEnv(home)
				switch selection {
				case "flag":
					args = append(args, "--api-url", tc[0])
				case "env":
					env = append(env, "AIMOUNT_API_URL="+tc[0])

				}
				c := exec.CommandContext(ctx, bin, args...)
				c.Env = env
				out, e := c.Output()
				rejected := strings.Contains(tc[0], "%") || strings.Contains(tc[0], "127.1") || strings.Contains(tc[0], "0177.")
				if rejected {
					var exit *exec.ExitError
					if !errors.As(e, &exit) || exit.ExitCode() != 1 {
						t.Fatalf("ambiguous endpoint not rejected: %v", e)
					}
					after, err := os.ReadFile(filepath.Join(dir, "auth.json"))
					if err != nil || !bytes.Equal(after, data) {
						t.Fatal("rejected endpoint changed authorization")
					}
					var envelope map[string]any
					if err := json.Unmarshal(out, &envelope); err != nil || envelope["ok"] != false {
						t.Fatalf("invalid rejection envelope: %s", out)
					}
					return
				}
				if e != nil {
					t.Fatal("canonical logout refused", e)
				}
				var result map[string]any
				if e = json.Unmarshal(out, &result); e != nil {
					t.Fatal(e)
				}
				value, ok := result["result"].(map[string]any)
				if !ok || result["ok"] != true || value["api"] != tc[1] || value["logged_out"] != true {
					t.Fatal("logout reported wrong canonical API")
				}
				data, e = os.ReadFile(filepath.Join(dir, "auth.json"))
				if e != nil {
					t.Fatal(e)
				}
				var after struct {
					Tokens map[string]string `json:"tokens"`
				}
				if e = json.Unmarshal(data, &after); e != nil {
					t.Fatal(e)
				}
				if len(after.Tokens) != 1 || after.Tokens["https://foreign.example"] != "foreign-synthetic-PAT" {
					t.Fatal("logout retained selected PAT or changed foreign entry")
				}
			})
		}
	}
}

const developmentConsent = `,"app_create":true,"management":{"app":"write","usage":true,"resources":{"agents":"full","models":"full","tools":"full","storages":"full","documents":"full","access":"full","app_credentials":true,"provider_credentials":true,"webhook_endpoint":true,"webhook_secrets":true,"agent_testing":true,"analytics":true,"diagnostics":true}}`

func TestExecutableDeviceValidatedHTTPSAndCancelledInFlight(t *testing.T) {
	bin := buildBinary(t)
	for _, scenario := range []string{"first-login", "revoked", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			cancelFlight := scenario == "cancelled"
			home := t.TempDir()
			dir := filepath.Join(home, "config", "aimount")
			if runtime.GOOS == "darwin" {
				dir = filepath.Join(home, "Library/Application Support/aimount")
			}
			authPath := filepath.Join(dir, "auth.json")
			fake := filepath.Join(home, "bin")
			os.Mkdir(fake, 0700)
			pidPath := filepath.Join(home, "pid")
			for _, name := range []string{"open", "xdg-open"} {
				os.WriteFile(filepath.Join(fake, name), []byte("#!/bin/sh\nprintf '%s' \"$PPID\" > \"$CLI_TEST_PID\"\n"), 0700)
			}
			entered := make(chan struct{})
			cancels := 0
			const revokedPAT = "revoked-synthetic-PAT"
			token := "aim_pat_0123456789ABCDEF_" + strings.Repeat("A", 43)
			release := make(chan struct{})
			defer close(release)
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" && strings.HasPrefix(r.URL.Path, "/v0/oauth/") {
					t.Error("bearer on OAuth")
				}
				switch r.URL.Path {
				case "/v0/oauth/device/authorization":
					io.WriteString(w, `{"device_code":"`+strings.Repeat("b", 43)+`","user_code":"BCDF-GHJK-LMNP","expires_in":60,"interval":5,"verification_uri":"https://console.example/device","verification_uri_complete":"https://console.example/device?request_id=dvr_0123456789ABCDEF"}`)
				case "/v0/oauth/token":
					io.ReadAll(r.Body)
					close(entered)
					if cancelFlight {
						select {
						case <-r.Context().Done():
						case <-release:
						}
						return
					}
					io.WriteString(w, `{"token_type":"Bearer","scope":"development","expires_in":3600,"access_token":"`+token+`"}`)
				case "/v0/oauth/device/cancel":
					cancels++
					io.WriteString(w, `{}`)
				case "/v1/management/tokens/current":
					if r.Method != "DELETE" || r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("wrong Device logout")
					}
					w.WriteHeader(204)
				case "/v0/auth/identity":
					if r.Header.Get("Authorization") == "Bearer "+revokedPAT {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusUnauthorized)
						io.WriteString(w, `{"error":{"code":"invalid_credential","message":"Unauthorized"}}`)
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("wrong PAT checked")
					}
					io.WriteString(w, `{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"`+developmentConsent+`}}`)
				case "/v1/management/organizations":
					io.WriteString(w, `{"items":[],"next_cursor":null}`)
				default:
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			if scenario == "revoked" {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(authPath, []byte(`{"tokens":{"`+s.URL+`":"`+revokedPAT+`"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ca := filepath.Join(home, "ca.pem")
			os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			c := ttyCommand(ctx, bin, "auth", "login", "--api-url", s.URL)
			c.Env = isolatedEnv(home, "PATH="+fake+":"+os.Getenv("PATH"), "SSL_CERT_FILE="+ca, "CLI_TEST_PID="+pidPath)
			var out bytes.Buffer
			c.Stdout = &out
			c.Stderr = &out
			if e := c.Start(); e != nil {
				t.Fatal(e)
			}
			if cancelFlight {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("token did not start")
				}
				b, e := os.ReadFile(pidPath)
				if e != nil {
					t.Fatal(e)
				}
				pid, e := strconv.Atoi(string(b))
				if e != nil {
					t.Fatal(e)
				}
				proc, e := os.FindProcess(pid)
				if e != nil {
					t.Fatal(e)
				}
				if e = proc.Signal(os.Interrupt); e != nil {
					t.Fatal(e)
				}
			}
			e := c.Wait()
			if cancelFlight && e == nil {
				t.Fatal("cancel succeeded")
			}
			if !cancelFlight && e != nil {
				t.Fatalf("login failed: %v %s", e, out.Bytes())
			}
			if strings.Contains(out.String(), token) || strings.Contains(out.String(), revokedPAT) {
				t.Fatal("token disclosed")
			}
			b, e := os.ReadFile(authPath)
			if cancelFlight {
				if !os.IsNotExist(e) || cancels != 1 {
					t.Fatal("cancel published or did not cancel once", e, cancels)
				}
			} else {
				if e != nil || !bytes.Contains(b, []byte(token)) || bytes.Contains(b, []byte(revokedPAT)) {
					t.Fatal("new PAT did not replace any old PAT", e)
				}
				for _, action := range []string{"status", "logout"} {
					args := []string{action, "--api-url", s.URL, "--json"}
					if action == "logout" {
						args = append([]string{"auth"}, args...)
					}
					p := exec.CommandContext(ctx, bin, args...)
					p.Env = c.Env
					raw, e := p.Output()
					if e != nil {
						t.Fatal(action, e, string(raw))
					}
					var v map[string]any
					if json.Unmarshal(raw, &v) != nil || v["ok"] != true {
						t.Fatal("bad auth result")
					}
				}
			}
		})
	}
}

func TestExecutableAuthLoginPreservesPATOnUnconfirmedRejection(t *testing.T) {
	bin := buildBinary(t)
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"non-JSON", "Unauthorized", "invalid_response", 401},
		{"missing code", `{"error":{"message":"Unauthorized"}}`, "request_failed", 401},
		{"unrecognized code", `{"error":{"code":"authentication_required"}}`, "authentication_required", 401},
		{"ambiguous code", `{"error":{"code":"authentication_required","code":"invalid_credential"}}`, "invalid_response", 401},
		{"wrong status", `{"error":{"code":"invalid_credential"}}`, "invalid_credential", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pat = "saved-synthetic-PAT"
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v0/auth/identity" || r.Header.Get("Authorization") != "Bearer "+pat {
					t.Error("unexpected request during credential check")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer s.Close()
			home := t.TempDir()
			dir := filepath.Join(home, "config", "aimount")
			if runtime.GOOS == "darwin" {
				dir = filepath.Join(home, "Library/Application Support/aimount")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "auth.json")
			before := []byte(`{"tokens":{"` + s.URL + `":"` + pat + `"}}`)
			if err := os.WriteFile(path, before, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, auth := range [][]string{{"status"}, {"auth", "login"}} {
				cmd := exec.CommandContext(ctx, bin, append([]string{"--api-url", s.URL, "--json"}, auth...)...)
				cmd.Env = isolatedEnv(home)
				out, err := cmd.Output()
				var envelope struct {
					OK    bool
					Error struct {
						Code    string
						Details struct{ Status int }
					}
				}
				if err == nil || json.Unmarshal(out, &envelope) != nil || envelope.OK || envelope.Error.Code != tc.code || envelope.Error.Details.Status != tc.status || bytes.Contains(out, []byte(pat)) {
					t.Errorf("auth %v: got error %q and HTTP status %d, want %q and %d (exit error: %v)", auth, envelope.Error.Code, envelope.Error.Details.Status, tc.code, tc.status, err)
				}
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
				t.Fatal("unconfirmed rejection changed saved authorization", err)
			}
		})
	}
}

func TestExecutableDefaultDeviceConsent(t *testing.T) {
	bin := buildBinary(t)
	for _, scenario := range []string{"denied", "missing-grant", "missing-identity-grant", "same-user", "different-user", "first-login", "expired", "logout", "other-login", "wrong-token", "wrong-user"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			fake := filepath.Join(home, "bin")
			if err := os.Mkdir(fake, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"open", "xdg-open"} {
				if err := os.WriteFile(filepath.Join(fake, name), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			const oldPAT = "old-synthetic-PAT"
			newPAT := "aim_pat_0123456789ABCDEF_" + strings.Repeat("A", 43)
			otherPAT := "aim_pat_0000000000000001_" + strings.Repeat("B", 43)
			var authorizations atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v0/auth/identity":
					user, scope := "usr_0123456789ABCDEF", ""
					switch r.Header.Get("Authorization") {
					case "Bearer " + otherPAT:
						if scenario != "other-login" {
							t.Error("unexpected concurrent PAT")
						}
						scope = developmentConsent
					case "Bearer " + oldPAT:
						scope = `,"app_credentials":true`
						if scenario == "expired" {
							w.WriteHeader(401)
							io.WriteString(w, `{"error":{"code":"invalid_credential"}}`)
							return
						}
					case "Bearer " + newPAT:
						scope = strings.Replace(developmentConsent, `"analytics":true`, `"analytics":true,"unknown":"`+newPAT+`"`, 1)
						if scenario == "missing-identity-grant" {
							scope = strings.Replace(developmentConsent, `"webhook_secrets":true,`, "", 1)
						}
						if scenario == "different-user" {
							user = "usr_0000000000000001"
						}
						if scenario == "wrong-token" {
							scope += `,"pat_id":"pat_0000000000000001"`
						}
					default:
						t.Error("wrong PAT checked")
					}
					io.WriteString(w, `{"principal":{"type":"user","user_id":"`+user+`"},"authentication":{"method":"pat"`+scope+`}}`)
				case "/v1/management/organizations":
					if scenario == "first-login" {
						io.WriteString(w, `{"items":[{"id":"org_0123456789ABCDEF","slug":"store","name":"Demo Store"}],"next_cursor":null}`)
					} else {
						io.WriteString(w, `{"items":[{"id":"org_0000000000000001","slug":"another","name":"Other"},{"id":"org_0123456789ABCDEF","slug":"store","name":"Demo Store"}],"next_cursor":null}`)
					}
				case "/v0/oauth/device/authorization":
					n := authorizations.Add(1)
					if r.FormValue("scope") != "development" || r.FormValue("client_id") != "aimount-app-cli" {
						t.Error("scope not requested with Device authorization")
					}
					code := strings.Repeat("b", 43)
					if n == 2 && scenario == "other-login" {
						code = strings.Repeat("c", 43)
					}
					io.WriteString(w, `{"device_code":"`+code+`","user_code":"BCDF-GHJK-LMNP","expires_in":60,"interval":5,"verification_uri":"https://console.example/device","verification_uri_complete":"https://console.example/device?request_id=dvr_0123456789ABCDEF"}`)
				case "/v0/oauth/token":
					if r.FormValue("scope") != "" || r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
						t.Error("wrong token polling parameters")
					}
					if scenario == "denied" {
						w.WriteHeader(http.StatusBadRequest)
						io.WriteString(w, `{"error":"access_denied"}`)
						return
					}
					pat := newPAT
					if scenario == "other-login" && r.FormValue("device_code") == strings.Repeat("c", 43) {
						pat = otherPAT
					} else if scenario == "logout" || scenario == "other-login" {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					scope := ""
					if scenario != "missing-grant" {
						scope = `,"scope":"development"`
					}
					if scenario == "wrong-user" {
						scope += `,"aimount_user_id":"usr_0000000000000001"`
					}
					patID := "pat_0123456789ABCDEF"
					if pat == otherPAT {
						patID = "pat_0000000000000001"
					}
					io.WriteString(w, `{"token_type":"Bearer","expires_in":3600,"aimount_pat_id":"`+patID+`","access_token":"`+pat+`"`+scope+`}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			ca := filepath.Join(home, "ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(home, "config", "aimount")
			if runtime.GOOS == "darwin" {
				dir = filepath.Join(home, "Library/Application Support/aimount")
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "auth.json")
			config := filepath.Join(dir, "config.json")
			configBefore := []byte(`{"contexts":{"` + s.URL + `":{"user_id":"usr_0123456789ABCDEF","organization_id":"org_0123456789ABCDEF"}}}`)
			if scenario != "first-login" {
				if err := os.WriteFile(path, []byte(`{"tokens":{"`+s.URL+`":"`+oldPAT+`","https://another.example":"other-api"}}`), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config, configBefore, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			env := isolatedEnv(home, "PATH="+fake+":"+os.Getenv("PATH"), "SSL_CERT_FILE="+ca)
			if scenario == "same-user" {
				saved := ttyCommand(ctx, bin, "auth", "login", "--api-url", s.URL)
				saved.Env = env
				if _, err := saved.CombinedOutput(); err != nil || authorizations.Load() != 0 {
					t.Fatal("implicit reconsent replaced a valid saved login", err)
				}
				plain := exec.CommandContext(ctx, bin, "auth", "login", "--api-url", s.URL, "--json")
				plain.Env = env
				if _, err := plain.CombinedOutput(); err != nil || authorizations.Load() != 0 {
					t.Fatal("non-interactive login started new authorization despite a saved PAT", err)
				}
			}
			interactiveLogin := func(ctx context.Context) *exec.Cmd {
				args := []string{"auth", "login", "--api-url", s.URL}
				if scenario != "first-login" {
					args = append(args, "--development")
				}
				cmd := ttyCommand(ctx, bin, args...)
				cmd.Env = env
				return cmd
			}
			attempt := interactiveLogin(ctx)
			var output bytes.Buffer
			attempt.Stdout, attempt.Stderr = &output, &output
			if err := attempt.Start(); err != nil {
				t.Fatal(err)
			}
			defer attempt.Wait()
			wantAuthorizations := int32(1)
			if scenario == "logout" || scenario == "other-login" {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("first token poll did not arrive")
				}
				if scenario == "logout" {
					logout := exec.CommandContext(ctx, bin, "auth", "logout", "--api-url", s.URL)
					logout.Env = env
					if err := logout.Run(); err != nil {
						close(release)
						t.Fatal("concurrent logout failed", err)
					}
				} else {
					wantAuthorizations++
					if out, err := interactiveLogin(ctx).CombinedOutput(); err != nil || bytes.Contains(out, []byte(otherPAT)) {
						close(release)
						t.Fatal("concurrent login failed or disclosed PAT", err)
					}
				}
				close(release)
			}
			err := attempt.Wait()
			out := output.Bytes()
			if authorizations.Load() != wantAuthorizations || bytes.Contains(out, []byte(newPAT)) || bytes.Contains(out, []byte(oldPAT)) || bytes.Contains(out, []byte("Choose Organization")) {
				t.Fatal("unexpected scoped authorization count/prompt or disclosed a PAT")
			}
			configAfter, configErr := os.ReadFile(config)
			if scenario == "first-login" && !os.IsNotExist(configErr) || scenario != "first-login" && (configErr != nil || !bytes.Equal(configAfter, configBefore)) {
				t.Fatal("login wrote global configuration")
			}
			if err == nil && (!bytes.Contains(out, []byte("Signed in")) || bytes.Contains(out, []byte("Demo Store"))) {
				t.Fatal("login must not select an Organization")
			}
			after, readErr := os.ReadFile(path)
			var auth struct{ Tokens map[string]string }
			if readErr != nil || json.Unmarshal(after, &auth) != nil || (scenario != "first-login" && auth.Tokens["https://another.example"] != "other-api") {
				t.Fatal("auth state unreadable or lost another API's authorization", readErr)
			}
			wantToken, wantError := newPAT, ""
			switch scenario {
			case "denied":
				wantToken, wantError = oldPAT, "Device consent denied"
			case "missing-grant", "missing-identity-grant":
				wantToken, wantError = oldPAT, "did not grant all requested permissions"
			case "different-user":
				wantToken, wantError = oldPAT, "different account"
			case "wrong-token", "wrong-user":
				wantToken, wantError = oldPAT, "does not match"
			case "logout":
				wantToken, wantError = "", "Saved authorization changed"
			case "other-login":
				wantToken, wantError = otherPAT, "Saved authorization changed"
			}
			if wantError != "" && scenario != "denied" && (!bytes.Contains(out, []byte("revoke")) || !bytes.Contains(out, []byte("pat_0123456789ABCDEF"))) {
				t.Fatal("missing unsaved token recovery guidance", scenario)
			}
			if auth.Tokens[s.URL] != wantToken || (err != nil) != (wantError != "") || !bytes.Contains(out, []byte(wantError)) {
				t.Fatal("wrong scoped login result or saved authorization", err)
			}
			if err != nil {
				return
			}
			if _, err := interactiveLogin(ctx).CombinedOutput(); err != nil || authorizations.Load() != wantAuthorizations {
				t.Fatal("repeat login requested consent twice", err)
			}
			status := exec.CommandContext(ctx, bin, "status", "--api-url", s.URL, "--json")
			status.Env = env
			out, err = status.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte(`"app_create":true`)) || !bytes.Contains(out, []byte(`"models":"full"`)) || !bytes.Contains(out, []byte(`"provider_credentials":true`)) || bytes.Contains(out, []byte(newPAT)) {
				t.Fatal("status did not safely project consent", err)
			}
		})
	}
}

func TestExecutableAppCredentials(t *testing.T) {
	bin := buildBinary(t)
	const env = "env_0123456789ABCDEF"
	const app = "app_0123456789ABCDEF"
	const id = "0000000000000002"
	const stamp = "2026-11-01T00:00:00Z"
	const base = "/v1/management/apps/" + app
	secret := strings.Repeat("A", 43)
	for _, tc := range []struct {
		name, group, scenario, expectedCode string
	}{
		{"runtime", "api-key", "success", ""},
		{"quota-write", "api-key", "success", ""},
		{"missing-scope", "api-key", "missing-scope", "permission_denied"},
		{"webhook", "webhook-secret", "success", ""},
		{"scope", "api-key", "unscoped", "app_credentials_required"},
		{"app-guard", "api-key", "guard", "invalid_response"},
		{"symlink", "api-key", "symlink", "credential_file_exists"},
		{"parent-symlink", "api-key", "parent-symlink", "credential_file_unavailable"},
		{"refusal", "webhook-secret", "refusal", "tool_secret_limit"},
		{"conflict", "api-key", "conflict", "credential_name_conflict"},
		{"unsafe-conflict-id", "webhook-secret", "unsafe-conflict-id", "credential_name_conflict"},
		{"server-error", "webhook-secret", "server-error", "credential_create_unknown"},
		{"lost-response", "webhook-secret", "lost-response", "credential_create_unknown"},
		{"crash", "api-key", "crash", ""},
		{"wrong-target", "api-key", "wrong-target", "credential_create_unknown"},
		{"wrong-token-id", "api-key", "wrong-token-id", "credential_create_unknown"},
		{"wrong-name", "webhook-secret", "wrong-name", "credential_create_unknown"},
		{"malformed-value", "webhook-secret", "malformed-value", "credential_file_unconfirmed"},
		{"race", "webhook-secret", "race", "credential_file_unconfirmed"},
		{"lost-stage", "api-key", "lost-stage", "credential_file_unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			final := filepath.Join(home, "secret")
			switch tc.scenario {
			case "symlink":
				if err := os.Symlink(filepath.Join(home, "missing"), final); err != nil {
					t.Fatal(err)
				}
			case "parent-symlink":
				link := filepath.Join(home, "linked")
				if err := os.Symlink(t.TempDir(), link); err != nil {
					t.Fatal(err)
				}
				final = filepath.Join(link, "secret")
			}
			route := base + "/environments/" + env + "/integration/tools/secrets"
			value := "whsec_" + secret
			runtimeKey := tc.group == "api-key"
			if runtimeKey {
				route = base + "/environments/" + env + "/keys"
				tokenID := id
				if tc.scenario == "wrong-token-id" {
					tokenID = "0000000000000004"
				}
				value = "aim_runtime_" + tokenID + "_" + secret
			}
			meta := `{"id":"` + id + `","created_at":"` + stamp + `","app_id":"` + app + `","name":"Production backend","future_hash":"` + value + `"}`
			withScope := tc.name == "quota-write" || tc.scenario == "missing-scope"
			if tc.name == "quota-write" {
				meta = strings.TrimSuffix(meta, "}") + `,"permissions":{"quotas":"write"}}`
			}
			if tc.scenario == "wrong-name" {
				meta = strings.Replace(meta, "Production backend", "wrong_name", 1)
			}
			var posts atomic.Int32
			var lists atomic.Int32
			var revokes atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer synthetic-PAT" || r.Header.Get("Idempotency-Key") != "" || r.Header.Get("If-Match") != "" {
					t.Error("unexpected auth or mutation headers")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /v0/auth/identity":
					scope := `,"management":{"resources":{"app_credentials":true,"webhook_secrets":true,"quota_adjustments":true}}`
					if tc.scenario == "missing-scope" {
						scope = ` ,"management":{"resources":{"app_credentials":true}}`
					}
					if tc.scenario == "unscoped" {
						scope = ""
					}
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"`+scope+`}}`)
				case "GET " + base, "GET /v1/management/apps/app_0000000000000001":
					io.WriteString(w, `{"id":"`+app+`","slug":"paperdesk","name":"Example","organization_id":"org_0123456789ABCDEF","type":"assistant","status":"active"}`)
				case "GET /v1/management/organizations/org_0123456789ABCDEF":
					io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
				case "GET " + base + "/environments/resolve":
					io.WriteString(w, `{"id":"`+env+`","app_id":"`+app+`","slug":"staging","type":"development"}`)
				case "POST " + route:
					attempt := posts.Add(1)
					body, _ := io.ReadAll(r.Body)
					want := `{"name":"Production backend"}`
					if runtimeKey {
						want = `{"name":"Production backend","permissions":{"agents":"read","files":"none","memory":"full","quotas":"read","sessions":"full","user_tokens":true,"users":"full"}}`
						if withScope {
							want = strings.Replace(want, `"quotas":"read"`, `"quotas":"write"`, 1)
						}
					}
					if string(body) != want || r.Header.Get("Content-Type") != "application/json" {
						t.Error("wrong credential create wire body")
					}
					entries, err := filepath.Glob(filepath.Join(home, ".aimount-credential-*"))
					if err != nil || len(entries) == 0 {
						t.Error("private staging absent at POST", err)
					}
					for _, entry := range entries {
						info, err := os.Lstat(entry)
						if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() != 0 {
							t.Error("staging must be an empty owner-only file before POST", err)
						}
					}
					if _, err := os.Lstat(final); !os.IsNotExist(err) {
						t.Error("final visible before file publication")
					}
					if _, err := os.Lstat(final + ".pending"); !os.IsNotExist(err) {
						t.Error("unexpected pending marker at POST", err)
					}
					conflict := func(existingID string) {
						w.WriteHeader(409)
						io.WriteString(w, `{"error":{"code":"credential_name_conflict","message":"`+value+`","details":{"credential_id":"`+existingID+`","future_hash":"`+value+`"}}}`)
					}
					switch tc.scenario {
					case "race", "crash":
						if attempt == 1 {
							close(entered)
							<-release
						} else {
							conflict(id)
							return
						}
					case "lost-stage":
						for _, entry := range entries {
							if err := os.Remove(entry); err != nil {
								t.Error("cannot simulate disappearing staging file", err)
							}
						}
					case "refusal":
						w.WriteHeader(409)
						io.WriteString(w, `{"error":{"code":"tool_secret_limit","message":"`+value+`"}}`)
						return
					case "conflict":
						conflict(id)
						return
					case "unsafe-conflict-id":
						conflict(value)
						return
					case "server-error":
						w.WriteHeader(503)
						io.WriteString(w, `{"error":{"code":"`+strings.ToLower(value)+`"}}`)
						return
					case "lost-response":
						if attempt > 1 {
							conflict(id)
							return
						}
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
						} else {
							conn.Close()
						}
						return
					}
					w.WriteHeader(201)
					if runtimeKey {
						target := env
						if tc.scenario == "wrong-target" {
							target = "env_0000000000000001"
						}
						io.WriteString(w, `{"id":"`+id+`","environment_id":"`+target+`","token":"`+value+`"}`)
					} else if tc.scenario == "malformed-value" {
						io.WriteString(w, meta)
					} else {
						io.WriteString(w, strings.TrimSuffix(meta, "}")+`,"secret":"`+value+`"}`)
					}
				case "GET " + route:
					lists.Add(1)
					if runtimeKey && r.URL.RawQuery == "" {
						revoked := strings.TrimSuffix(strings.Replace(meta, id, "0000000000000003", 1), "}") + `,"revoked_at":"` + stamp + `"}`
						io.WriteString(w, `{"environment_id":"`+env+`","items":[`+revoked+`],"next_cursor":"synthetic+/"}`)
						return
					}
					if runtimeKey {
						if r.URL.Query().Get("cursor") != "synthetic+/" {
							t.Error("runtime key list did not advance cursor")
						}
						expired := strings.TrimSuffix(meta, "}") + `,"expires_at":"2026-11-02T00:00:00Z"}`
						io.WriteString(w, `{"environment_id":"`+env+`","items":[`+expired+`],"next_cursor":null}`)
					} else {
						io.WriteString(w, `{"items":[`+meta+`]}`)
					}
				case "DELETE " + route + "/" + id:
					revokes.Add(1)
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer s.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			expected := "id:" + app
			if tc.scenario == "guard" {
				expected = "id:app_0000000000000001"
			}
			command := func(action string, extra ...string) *exec.Cmd {
				args := append([]string{"app", tc.group, action, expected, "--json", "--api-url", s.URL, "--env", "id:" + env}, extra...)
				cmd := exec.CommandContext(ctx, bin, args...)
				cmd.Env = isolatedEnv(home, "AIMOUNT_ACCESS_TOKEN=synthetic-PAT")
				return cmd
			}
			parse := func(raw []byte, err error, action, expectedCode string) map[string]any {
				t.Helper()
				var envelope struct {
					Command string         `json:"command"`
					Result  map[string]any `json:"result"`
					Error   struct {
						Code, Message string
						Details       map[string]any
					} `json:"error"`
				}
				if bytes.Contains(bytes.ToLower(raw), []byte(strings.ToLower(value))) || bytes.Contains(raw, []byte("future_hash")) || bytes.Contains(raw, []byte("synthetic-PAT")) {
					t.Fatal("credential leaked in process output")
				}
				if json.Unmarshal(raw, &envelope) != nil || envelope.Command != "app "+tc.group+" "+action || envelope.Error.Code != expectedCode || (err != nil) != (expectedCode != "") {
					t.Fatalf("wrong %s envelope: %s, %v", action, raw, err)
				}
				switch expectedCode {
				case "credential_file_unconfirmed":
					if len(envelope.Error.Details) != 2 || envelope.Error.Details["id"] != id || envelope.Error.Details["app_id"] != app || !strings.Contains(envelope.Error.Message, id) || !strings.Contains(envelope.Error.Message, app) {
						t.Fatal("known issuance did not report exact safe IDs")
					}
				case "credential_create_unknown":
					want := "aimount app " + tc.group + " list id:" + app + " --env id:" + env + " --api-url '" + s.URL + "'"
					if !strings.Contains(envelope.Error.Message, want) {
						t.Fatal("credential recovery lost its target")
					}
					if len(envelope.Error.Details) != 0 || strings.Contains(envelope.Error.Message, id) {
						t.Fatal("unknown issuance claimed a credential ID")
					}
				case "credential_name_conflict":
					wantID := tc.scenario != "unsafe-conflict-id"
					gotID, present := envelope.Error.Details["credential_id"]
					if err.(*exec.ExitError).ExitCode() != 2 || envelope.Error.Details["status"] != float64(409) || present != wantID || wantID && gotID != id || strings.Contains(envelope.Error.Message, id) != wantID {
						t.Fatal("wrong safe conflict status, code, or ID")
					}
				}
				return envelope.Result
			}
			args := []string{"--out", final, "--name", "Production backend"}
			if withScope {
				args = append(args, "--quotas-write")
			}
			cmd := command("create", args...)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cancel()
				_ = cmd.Wait()
			}()
			if tc.scenario == "race" || tc.scenario == "crash" {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("POST did not arrive")
				}
				if tc.scenario == "crash" {
					if err := cmd.Process.Kill(); err != nil {
						t.Fatal(err)
					}
					if err := cmd.Wait(); err == nil {
						t.Fatal("process did not stop")
					}
					raw, err := command("create", args...).CombinedOutput()
					parse(raw, err, "create", "credential_name_conflict")
				} else {
					raw, err := command("create", "--out", final, "--name", "Other backend").CombinedOutput()
					parse(raw, err, "create", "credential_file_unavailable")
					if err := os.WriteFile(final, []byte("do not replace"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				close(release)
			}
			var result map[string]any
			if tc.scenario != "crash" {
				err := cmd.Wait()
				result = parse(out.Bytes(), err, "create", tc.expectedCode)
			}
			expectedPosts := int32(1)
			switch tc.scenario {
			case "unscoped", "missing-scope", "guard", "symlink", "parent-symlink":
				expectedPosts = 0
			case "crash":
				expectedPosts = 2
			}
			if posts.Load() != expectedPosts || revokes.Load() != 0 {
				t.Fatalf("unexpected mutation count: POST=%d DELETE=%d", posts.Load(), revokes.Load())
			}
			if tc.scenario == "lost-response" {
				raw, err := command("create", args...).CombinedOutput()
				parse(raw, err, "create", "credential_name_conflict")
				if posts.Load() != 2 {
					t.Fatal("manual retry did not reach the server once")
				}
			}
			if tc.expectedCode == "credential_name_conflict" {
				text := command("create", args...)
				text.Args = append(text.Args[:5], text.Args[6:]...) // Drop --json.
				raw, err := text.CombinedOutput()
				if err == nil || !bytes.Contains(raw, []byte("name already in use")) || bytes.Contains(raw, []byte("credential_name_conflict")) || bytes.Contains(raw, []byte(id)) != (tc.scenario == "conflict") || bytes.Contains(raw, []byte(value)) {
					t.Fatal("text did not report only safe conflict data", err)
				}
			}
			if _, err := os.Lstat(final + ".pending"); !os.IsNotExist(err) {
				t.Fatal("unexpected pending marker", err)
			}
			entries, err := filepath.Glob(filepath.Join(home, ".aimount-credential-*"))
			wantStages := 0
			if tc.scenario == "crash" {
				wantStages = 1
			}
			if err != nil || len(entries) != wantStages {
				t.Fatal("wrong staging state after create", entries, err)
			}
			if tc.scenario != "success" && tc.scenario != "race" && tc.scenario != "symlink" {
				if _, err := os.Lstat(final); !os.IsNotExist(err) {
					t.Fatal("secret published despite failed create", err)
				}
			}
			if tc.scenario == "race" {
				b, err := os.ReadFile(final)
				if err != nil || string(b) != "do not replace" {
					t.Fatal("existing entry overwritten", err)
				}
			}
			if tc.scenario == "success" {
				b, err := os.ReadFile(final)
				info, statErr := os.Lstat(final)
				if err != nil || statErr != nil || string(b) != value || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
					t.Fatal("secret file missing, wrong, or not owner-only", err, statErr)
				}
				if result["id"] != id || result["app_id"] != app || result["name"] != "Production backend" {
					t.Fatal("create metadata missing")
				}
				raw, err := command("list").CombinedOutput()
				items, _ := parse(raw, err, "list", "")["items"].([]any)
				if withScope && (!bytes.Contains(raw, []byte(`"scopes":["quotas:write"]`)) || result["scopes"] == nil) {
					t.Fatal("quota write privilege not disclosed")
				}
				pages := int32(1)
				if runtimeKey {
					pages = 2
				}
				if len(items) != int(pages) || items[len(items)-1].(map[string]any)["id"] != id || items[len(items)-1].(map[string]any)["name"] != "Production backend" || lists.Load() != pages {
					t.Fatal("wrong list results")
				}
				raw, err = command("revoke", id, "--yes").CombinedOutput()
				result = parse(raw, err, "revoke", "")
				if result["id"] != id || result["revoked"] != true || revokes.Load() != 1 || lists.Load() != 2*pages {
					t.Fatal("exact-ID revoke did not inspect the selected ID")
				}
				raw, err = command("revoke", "id:"+id, "-y").CombinedOutput()
				result = parse(raw, err, "revoke", "")
				if result["id"] != id || result["revoked"] != true || revokes.Load() != 2 || lists.Load() != 3*pages {
					t.Fatal("prefixed ID did not delete the exact unrevoked ID after all pages")
				}
			}
		})
	}
}

type processOutput struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
}

func (p *processOutput) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, e := p.buf.Write(b)
	select {
	case p.notify <- struct{}{}:
	default:
	}
	return n, e
}
func (p *processOutput) String() string { p.mu.Lock(); defer p.mu.Unlock(); return p.buf.String() }
