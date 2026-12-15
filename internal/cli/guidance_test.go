package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectHintRequiresOneActiveNewApp(t *testing.T) {
	store := object{"slug": "store"}
	past := object{"slug": "past", "archived": true}
	create := object{"kind": "app", "slug": "store", "operation": "CREATE"}
	for _, tc := range []struct {
		apps, changes []object
		want          string
	}{
		{[]object{store}, []object{create}, "store"},
		{[]object{past, store}, []object{create}, "store"},
		{[]object{store, {"slug": "second"}}, []object{create}, ""},
		{[]object{past}, []object{{"kind": "app", "slug": "past", "operation": "CREATE"}}, ""},
		{[]object{store}, []object{{"kind": "app", "slug": "store", "operation": "UPDATE"}}, ""},
		{[]object{store}, nil, ""},
	} {
		if got := createdActiveApp(tc.apps, tc.changes); got != tc.want {
			t.Errorf("apps %v changes %v: got %q, want %q", tc.apps, tc.changes, got, tc.want)
		}
	}
}

func TestStatusGuidance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "prj_0123456789ABCDEF"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF","display_name":"Alex"},"authentication":{"method":"pat"}}`)
		case "GET /v0/projects/" + id:
			io.WriteString(w, `{"id":"`+id+`","name":"My Store","slug":"store","status":"active"}`)
		default:
			t.Error("unexpected status request", req.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "config.json"), object{"api_url": s.URL}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Chdir(root)
	run := func(flags ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if Main(t.Context(), append([]string{"status"}, flags...), map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr) != 0 {
			t.Fatal(&stderr)
		}
		return out.String()
	}
	if got := run(); !strings.Contains(got, "Alex") || !strings.Contains(got, "Next: aimount link\n") {
		t.Error("missing account or link guidance", got)
	}
	for _, override := range []bool{false, true} {
		env := map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}
		if override {
			env["AIMOUNT_PROJECT"] = "id:prj_0000000000000001"
		}
		var out, stderr bytes.Buffer
		if Main(t.Context(), []string{"link", "id:" + id}, env, os.Stdin, &out, &stderr) != 0 {
			t.Fatal(&stderr)
		}
		want := "aimount apply"
		if override {
			want += " --project id:" + id
		}
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("unexpected link guidance: %s", &out)
		}
	}
	if got := run(); !strings.Contains(got, "Next: aimount pull\n") || strings.Contains(got, id) {
		t.Error("missing clean pull hint", got)
	}
	writeFiles(t, root, map[string]string{"apps/store.yaml": "not valid YAML: ["})
	if got := run(); !strings.Contains(got, "My Store") || !strings.Contains(got, "Next: aimount plan\n") || !strings.Contains(got, "Project linked") {
		t.Error("status must find files without validating them", got)
	}
	if got := run("--verbose"); !strings.Contains(got, id) {
		t.Error("verbose missing Project ID")
	}
	var response struct{ Result map[string]any }
	if err := json.Unmarshal([]byte(run("--json")), &response); err != nil || response.Result["saved_project"] != id || len(response.Result) != 9 {
		t.Error("status JSON changed", err, response.Result)
	}
	writeFiles(t, root, map[string]string{".aimount/project.json": `{"project_id":"prj_0000000000000001"}`})
	if got := run("--project", "id:"+id); !strings.Contains(got, "override") || !strings.Contains(got, "Next: aimount plan --project id:"+id) {
		t.Error("temporary override lost", got)
	}
	missing := filepath.Join(root, "missing")
	if got := run("--project", "id:"+id, "--dir", missing); !strings.Contains(got, "Create the directory") || strings.Contains(got, "aimount pull") {
		t.Error("suggested an unusable pull", got)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("status created a missing directory")
	}
	if _, err := os.Stat(filepath.Join(root, ".aimount/pull.lock")); !os.IsNotExist(err) {
		t.Error("status created a lock")
	}
}

func TestProjectRecoveryUsesOnlyResolvedOrganization(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const current = "org_0000000000000001"
	const owner = "org_0000000000000002"
	const id = "prj_0000000000000002"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","project_create":true}}`)
		case "GET /v0/organizations":
			io.WriteString(w, `{"items":[{"id":"`+owner+`","name":"Beta","slug":"beta"}],"next_cursor":null}`)
		case "GET /v0/organizations/" + owner + "/projects":
			io.WriteString(w, `{"items":[{"id":"`+id+`","slug":"store","name":"Store","status":"active"}],"next_cursor":null}`)
		case "GET /v0/projects/" + id:
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"code":"permission_denied"}}`)
		case "POST /v0/organizations/" + owner + "/projects":
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"code":"slug_reserved","message":"private-marker"}}`)
		default:
			t.Error("unexpected fallback", req.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "config.json"), object{"contexts": object{s.URL: object{"user_id": "usr_0123456789ABCDEF", "organization_id": current}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "--project", "beta/store"}, "aimount project list --org id:" + owner},
		{[]string{"status", "--project", "id:" + id}, "aimount org list"},
		{[]string{"project", "create", "--org", "id:" + owner, "--slug", "trash", "--name", "Store"}, "Choose another slug"},
	} {
		var out, stderr bytes.Buffer
		if Main(t.Context(), append(tc.args, "--api-url", s.URL), map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr) != 1 ||
			!strings.Contains(stderr.String(), tc.want) || strings.Contains(stderr.String(), current) || strings.Contains(stderr.String(), "private-marker") {
			t.Errorf("%v: %s", tc.args, &stderr)
		}
	}
}

func TestReadableProjectFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v0/auth/identity" {
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
			return
		}
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"code":"not_found","message":"private-marker"}}`)
	}))
	defer s.Close()
	for _, flag := range []string{"", "--verbose", "--json"} {
		args := []string{"status", "--project", "id:prj_0123456789ABCDEF", "--api-url", s.URL}
		if flag != "" {
			args = append(args, flag)
		}
		var stdout, stderr bytes.Buffer
		if Main(t.Context(), args, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &stdout, &stderr) != 1 {
			t.Fatal("unexpected exit")
		}
		text := stdout.String() + stderr.String()
		if strings.Contains(text, "private-marker") || !strings.Contains(text, "not found or unavailable") || !strings.Contains(text, "aimount org list") || strings.Contains(text, "aimount project list") || !strings.Contains(text, s.URL) {
			t.Errorf("missing or unsafe guidance %q", text)
		}
		if strings.Contains(text, "HTTP: 404") != (flag == "--verbose") || strings.Contains(text, "not_found") != (flag != "") {
			t.Errorf("wrong diagnostic level %q", text)
		}
	}
}
