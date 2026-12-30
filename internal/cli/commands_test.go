package cli

import (
	"bytes"
	"context"
	"io"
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
		o, err := parseOptions([]string{"status", "--dir", dir}, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		printText(&out, Result{Command: "status", Value: object{}}, o)
		if strings.Contains(out.String(), "aimount apply") || strings.Contains(out.String(), "aimount pull") || !strings.Contains(out.String(), "--dir") {
			t.Errorf("unsafe directory became a command: %q", out.String())
		}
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
		io.WriteString(w, `{"principal":{"user_id":"`+user+`"},"authentication":{"method":"pat","app_create":true}}`)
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

func TestBindingStaysInSelectedDirectory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "app_0123456789ABCDEF"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v1/management/organizations/org_0123456789ABCDEF":
			io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
		case "/v1/management/apps/" + id:
			io.WriteString(w, `{"id":"`+id+`","name":"Demo","slug":"demo","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
		default:
			t.Error("unexpected request", req.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	r := runner{ctx: t.Context(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "fixture"}, errOut: io.Discard}
	const binding = `{"app_id":"app_0000000000000001","api_url":"https://api.example.test"}`
	for _, command := range []string{"link", "unlink", "status"} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			writeFiles(t, root, map[string]string{"other/app.json": binding})
			if err := os.Symlink("other", filepath.Join(root, ".aimount")); err != nil {
				t.Fatal(err)
			}
			o := Options{Command: command, Root: root, API: server.URL, Yes: true}
			if command == "link" {
				o.App = "id:" + id
			}
			_, err := r.run(o)
			data, readErr := os.ReadFile(filepath.Join(root, "other/app.json"))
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
		result, err := r.run(Options{Command: "link", Root: root, API: server.URL, App: "id:" + id})
		if err != nil || len(result.Warnings) > 0 {
			t.Fatal("unnecessary write to .gitignore", result.Warnings, err)
		}
	})
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"notes": "keep"})
	if err := os.Symlink("notes", filepath.Join(root, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	result, err := r.run(Options{Command: "link", Root: root, API: server.URL, App: "id:" + id})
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
	if err := os.Symlink("../notes", filepath.Join(root, ".aimount/app.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = r.run(Options{Command: "unlink", Root: root}); err == nil || !strings.Contains(err.Error(), "aimount link") {
		t.Fatal("symlinked binding must be refused with recovery guidance", err)
	}
	if err := os.Remove(filepath.Join(root, ".aimount/app.json")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{".aimount/app.json": "not a binding"})
	if _, err = r.run(Options{Command: "unlink", Root: root}); err == nil || !strings.Contains(err.Error(), "aimount link") || !strings.Contains(err.Error(), "--dir '"+root+"'") || strings.Contains(err.Error(), "not a binding") {
		t.Fatal("malformed binding must be refused with safe recovery guidance", err)
	}
}

func TestLinkKeepsReviewedDirectory(t *testing.T) {
	root := t.TempDir()
	const old = `{"app_id":"app_0000000000000001","api_url":"https://api.example.test"}`
	writeFiles(t, root, map[string]string{".aimount/app.json": old})
	dir, err := openStackDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, err := updateBinding(t.Context(), dir, nil, object{"api_url": defaultAPI, "app_id": "app_0123456789ABCDEF"}); err == nil {
		t.Fatal("overwrote a newly linked app without review")
	}
	if err := os.Rename(filepath.Join(root, ".aimount"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("moved", filepath.Join(root, ".aimount")); err != nil {
		t.Fatal(err)
	}
	if _, err := updateBinding(t.Context(), dir, object{"app_id": "app_0000000000000001"}, object{"api_url": defaultAPI, "app_id": "app_0123456789ABCDEF"}); err == nil {
		t.Fatal("followed state symlink after approval")
	}
	if data, err := os.ReadFile(filepath.Join(root, "moved/app.json")); err != nil || string(data) != old {
		t.Fatal("changed previous binding", err)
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

func TestLinkChecksCancellationAndConcurrentNoOp(t *testing.T) {
	const old = "app_0000000000000001"
	const next = "app_0000000000000002"
	for _, scenario := range []string{"cancel", "concurrent", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			binding := filepath.Join(root, ".aimount/app.json")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
					return
				case "/v1/management/organizations/org_0123456789ABCDEF":
					io.WriteString(w, `{"id":"org_0123456789ABCDEF","slug":"acme","name":"Acme"}`)
					return
				case "/v1/management/apps/" + old, "/v1/management/apps/" + next:
					switch scenario {
					case "cancel":
						cancel()
						return
					case "concurrent":
						if err := atomicJSON(binding, object{"app_id": next, "api_url": "http://" + req.Host}); err != nil {
							t.Error(err)
						}
					}

				default:
					t.Error("unexpected request", req.URL.Path)
					w.WriteHeader(404)
					return
				}
				io.WriteString(w, `{"id":"`+strings.TrimPrefix(req.URL.Path, "/v1/management/apps/")+`","slug":"store","name":"Store","type":"assistant","organization_id":"org_0123456789ABCDEF","status":"active"}`)
			}))
			defer server.Close()
			writeFiles(t, root, map[string]string{".aimount/app.json": wire(object{"app_id": old, "api_url": server.URL})})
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
			if err != nil || got != exit || !bytes.Contains(data, []byte(want)) || (exit == 0) != strings.Contains(out.String(), "App linked") || (scenario != "concurrent" && !os.SameFile(before, after)) {
				t.Fatal("wrong link outcome", got, err, &out)
			}
			if _, err := os.Stat(filepath.Join(root, ".gitignore")); !os.IsNotExist(err) {
				t.Fatal("unexpected ignore rewrite")
			}
		})
	}
}
