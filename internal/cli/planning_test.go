package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlanAndApplyUseServerPlannerWithoutPrefetch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, command := range []string{"plan", "apply"} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			// Shape is valid; the missing dependency is interpreted by the API, not a preliminary export.
			writeFiles(t, root, map[string]string{"apps/product.yaml": strings.Replace(appYAML, "models: []\n  agents: []", "models: [{model: alias, as: fast}]\n  agents: [{agent: alias, as: main, storages: [docs]}]", 1)})
			plans, prefetches := 0, 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case req.URL.Path == "/v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case req.URL.Path == "/v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Example Project",`+testProjectOwner+`"status":"active"}`)
				case strings.HasSuffix(req.URL.Path, "/stack/plan"):
					plans++
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":{"code":"validation_failed"}}`)
				default:
					prefetches++
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer s.Close()
			r := runner{ctx: context.Background(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, errOut: io.Discard}
			_, err := r.run(Options{Command: command, Root: root, API: s.URL, Project: "id:prj_0123456789ABCDEF", NonInteractive: true})
			if api, ok := err.(*APIError); !ok || api.Code != "validation_failed" || plans != 1 || prefetches != 0 {
				t.Fatalf("wrong planning boundary: err=%v plans=%d other requests=%d", err, plans, prefetches)
			}
		})
	}
}

func TestApplyRequireEmptyGuardsPlanReadSet(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"apps/product.yaml": appYAML})
	const create = `[{"kind":"app","slug":"product","operation":"CREATE"}]`
	for _, tc := range []struct {
		name, resources, bindings, changes, code string
	}{
		{"resource without binding", `[{"kind":"app","id":"app_0123456789ABCDEF","etag":"opaque"}]`, `[]`, create, "stack_not_empty"},
		{"storage binding without resource", `[]`, `[{"kind":"storage","slug":"docs","id":"sto_0123456789ABCDEF"}]`, create, "stack_not_empty"},
		{"missing read-set bindings", `[]`, `null`, create, "invalid_response"},
		{"no changes despite empty stack", `[]`, `[]`, `[]`, "stack_plan_empty"},
		{"new credential condition is not an existing resource", `[]`, `[]`, create, "confirmation_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "GET /v0/auth/identity":
					io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
				case "GET /v0/projects/prj_0123456789ABCDEF":
					io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Example Project",`+testProjectOwner+`"status":"active"}`)
				case "POST /v0/projects/prj_0123456789ABCDEF/stack/plan":
					io.WriteString(w, `{"version":1,"read_set":{"resources":`+tc.resources+`,"bindings":`+tc.bindings+`,"credentials":[{"kind":"model","id":"","slug":"new_model","target":"primary","version":0}],"membership_incarnation":"membership","membership_version":1,"membership_access_epoch":0,"project_lifecycle_epoch":0,"storage_dependency_digest":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},"changes":`+tc.changes+`}`)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					http.NotFound(w, req)
				}
			}))
			defer s.Close()
			args := []string{"apply", "--require-empty", "--api-url", s.URL, "--project", "id:prj_0123456789ABCDEF", "--dir", root, "--json"}
			if tc.code != "confirmation_required" {
				args = append(args, "--yes")
			}
			env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}
			o, err := parseOptions(args, env, false)
			if err != nil {
				t.Fatal(err)
			}
			r := runner{ctx: context.Background(), env: env, errOut: io.Discard}
			_, err = r.run(o)
			if command, ok := err.(*CommandError); ok && command.Code == tc.code {
				return
			}
			if api, ok := err.(*APIError); !ok || api.Code != tc.code {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
}

func TestApplyRejectsRetiredYAMLFieldsBeforePlanning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects/prj_0123456789ABCDEF":
			io.WriteString(w, `{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Example Project",`+testProjectOwner+`"status":"active"}`)
		default:
			t.Errorf("unexpected request for invalid authored YAML: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	for _, change := range []struct{ from, to string }{
		{"slug: product", "name: product"},
		{"name: Product assistant", "display_name: Product assistant"},
	} {
		writeFiles(t, root, map[string]string{"apps/product.yaml": strings.Replace(appYAML, change.from, change.to, 1)})
		r := runner{ctx: context.Background(), env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, errOut: io.Discard}
		_, err := r.run(Options{Command: "apply", Root: root, API: s.URL, Project: "id:prj_0123456789ABCDEF", NonInteractive: true, Yes: true})
		if _, ok := err.(*fileErrors); !ok {
			t.Fatalf("expected a local validation error for %q, got %v", change.to, err)
		}
	}
}
