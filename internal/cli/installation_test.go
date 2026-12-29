package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAppCreation(t *testing.T) {
	const org = "org_0123456789ABCDEF"
	const app = "app_0123456789ABCDEF"
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v0/auth/identity":
			grant := `"app_create":true`
			if r.Header.Get("Authorization") == "Bearer old" {
				grant = `"project_create":true`
			}
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat",`+grant+`}}`)
		case "GET /v1/management/organizations/" + org:
			io.WriteString(w, `{"id":"`+org+`","name":"Acme","slug":"acme","role":"developer"}`)
		case "POST /v1/management/organizations/" + org + "/apps":
			raw, _ := io.ReadAll(r.Body)
			if string(raw) != `{"name":"Store"}` || r.Header.Get("Idempotency-Key") == "" {
				t.Error("wrong creation")
			}
			if writes.Add(1) > 1 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"app_id":"`+app+`","production_id":"env_0123456789ABCDEF","extra":"ignored"}`)
		case "GET /v1/management/apps/" + app:
			io.WriteString(w, `{"id":"`+app+`","name":"Store","slug":"store","organization_id":"`+org+`","type":"assistant","status":"active"}`)
		default:
			t.Error("unexpected App request", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	for _, tc := range []struct{ token, code string }{{"old", "app_create_required"}, {"new", app}, {"new", "app_create_unknown"}} {
		var out bytes.Buffer
		code := Main(t.Context(), []string{"app", "create", "--dir", root, "--name", "Store", "--org", "id:" + org, "--json"}, map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": tc.token}, os.Stdin, &out, &out)
		if (code == 0) != (tc.code == app) || !strings.Contains(out.String(), tc.code) || strings.Contains(out.String(), "ignored") {
			t.Fatal(code, out.String())
		}
	}
	if writes.Load() != 2 {
		t.Fatal("wrong attempt count")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal("created local binding")
	}
}

func TestAppLinkAndStatus(t *testing.T) {
	const org = "org_0123456789ABCDEF"
	const app = "app_0123456789ABCDEF"
	const other = "app_0000000000000001"
	const env = "env_0123456789ABCDEF"
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("unexpected authority")
		}
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v1/management/organizations/resolve?slug=acme":
			io.WriteString(w, `{"id":"`+org+`","slug":"acme","alias":false}`)
		case "/v1/management/organizations":
			io.WriteString(w, `{"items":[{"id":"`+org+`","name":"Acme","slug":"acme"}],"next_cursor":null}`)
		case "/v1/management/organizations/" + org + "/apps":
			io.WriteString(w, `{"items":[{"id":"`+app+`","name":"Shop","slug":"shop","type":"assistant","organization_id":"`+org+`","status":"active","extra":"private-field"}],"next_cursor":"next"}`)
		case "/v1/management/organizations/" + org + "/apps?cursor=next":
			io.WriteString(w, `{"items":[{"id":"`+other+`","name":"Other","slug":"other","type":"assistant","organization_id":"`+org+`","status":"active"}],"next_cursor":null}`)
		case "/v1/management/organizations/" + org + "/apps/resolve?slug=old":
			io.WriteString(w, `{"id":"`+app+`","slug":"shop","alias":true}`)
		case "/v1/management/organizations/" + org:
			io.WriteString(w, `{"id":"`+org+`","slug":"acme","name":"Acme"}`)
		case "/v1/management/apps/" + app:
			io.WriteString(w, `{"id":"`+app+`","name":"Shop","slug":"shop","type":"assistant","organization_id":"`+org+`","status":"active","extra":"private-field"}`)
		case "/v1/management/apps/" + other:
			io.WriteString(w, `{"id":"`+other+`","name":"Other","slug":"other","type":"assistant","organization_id":"`+org+`","status":"active"}`)
		case "/v1/management/apps/" + other + "/environments/resolve":
			io.WriteString(w, `{"app_id":"`+other+`","id":"env_0000000000000001","slug":"production","type":"production"}`)
		case "/v1/management/apps/" + app + "/environments/resolve?slug=dev":
			io.WriteString(w, `{"app_id":"`+app+`","id":"`+env+`","slug":"dev","type":"development"}`)
		case "/v1/management/apps/" + app + "/environments/resolve":
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"code":"environment_required"}}`)
		default:
			t.Error("unexpected route", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	settings := map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}
	run := func(success bool, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		code := Main(t.Context(), append(args, "-d", root, "--json"), settings, os.Stdin, &out, &diag)
		if (code == 0) != success || strings.Contains(out.String(), "private-field") {
			t.Fatal(args, code, out.String(), diag.String())
		}
		return out.String()
	}
	for _, args := range [][]string{{"project", "list"}, {"status", "--project", "id:prj_0123456789ABCDEF"}, {"link", "id:prj_0123456789ABCDEF"}, {"app", "info", "shop"}} {
		run(false, args...)
	}
	if hits.Load() != 0 {
		t.Fatal("retired targets attempted discovery")
	}
	const obsolete = `{"project_id":"prj_0123456789ABCDEF","api_url":"https://invalid.invalid"}`
	writeFiles(t, root, map[string]string{".aimount/project.json": obsolete})
	settings["AIMOUNT_PROJECT"] = "id:prj_0123456789ABCDEF"
	if got := run(true, "status"); !strings.Contains(got, `"app":null`) || strings.Contains(got, "project") {
		t.Fatal(got)
	}
	for _, cmd := range []string{"plan", "apply", "pull"} {
		if got := run(false, cmd); !strings.Contains(got, "app_required") {
			t.Fatal(got)
		}
	}
	run(true, "link", "acme/old")
	run(true, "link", "--app", "id:"+app)
	settings["AIMOUNT_APP"] = "id:" + app
	run(true, "link")
	delete(settings, "AIMOUNT_APP")
	for _, args := range [][]string{{"app", "list"}, {"app", "list", "--org", "acme"}} {
		got := run(true, args...)
		if !strings.Contains(got, `"saved_app":"`+app+`"`) || !strings.Contains(got, other) || !strings.Contains(got, `"organization":{"id":"`+org+`"`) {
			t.Fatal(got)
		}
	}
	for _, args := range [][]string{{"app", "info"}, {"app", "info", "acme/old"}, {"app", "info", "--app", "id:" + app}} {
		if got := run(true, args...); !strings.Contains(got, `"app_id":"`+app+`"`) {
			t.Fatal(got)
		}
	}
	path := filepath.Join(root, ".aimount/app.json")
	original, e := os.ReadFile(path)
	if e != nil || !bytes.Contains(original, []byte(app)) || bytes.Contains(original, []byte(env)) {
		t.Fatal("wrong binding", e)
	}
	if !strings.Contains(run(false, "status"), "environment_required") {
		t.Fatal("implicit Production")
	}
	if !strings.Contains(run(true, "status", "--env", "dev"), env) {
		t.Fatal("no Environment")
	}
	if got := run(true, "status", "--app", "id:"+other); !strings.Contains(got, `"override":true`) {
		t.Fatal(got)
	}
	second := httptest.NewServer(server.Config.Handler)
	defer second.Close()
	if got := run(true, "status", "--api-url", second.URL, "--app", "id:"+other); !strings.Contains(got, second.URL) {
		t.Fatal(got)
	}
	before := hits.Load()
	settings["AIMOUNT_APP"] = "id:" + other
	run(false, "status")
	delete(settings, "AIMOUNT_APP")
	run(false, "link", "acme/old", "--app", "id:"+app)
	run(false, "link")
	writeFiles(t, root, map[string]string{"aimount.yaml": "app: id:app_0000000000000001"})
	run(false, "status", "--env", "dev")
	writeFiles(t, root, map[string]string{"aimount.yaml": "app: id:" + app + "\nenvironment: dev"})
	run(false, "status", "--env", "production")
	run(false, "status", "--app", "id:app_0000000000000001")
	run(false, "status", "--api-url", "https://conflict.invalid")
	if hits.Load() != before {
		t.Fatal("conflicting identity sent")
	}
	run(true, "status")
	current, _ := os.ReadFile(path)
	if !bytes.Equal(current, original) {
		t.Fatal("status changed link")
	}
	run(true, "unlink")
	if _, e := os.Stat(path); !os.IsNotExist(e) {
		t.Fatal("binding survived unlink")
	}
	if b, e := os.ReadFile(filepath.Join(root, ".aimount/project.json")); e != nil || string(b) != obsolete {
		t.Fatal("unlink touched unrelated file")
	}
}
