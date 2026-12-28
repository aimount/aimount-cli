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
	"sync/atomic"
	"testing"
)

func TestDirectoryTargetsAreInstallationScoped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "prj_0123456789ABCDEF"
	var requests atomic.Int32
	server := func(label string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			requests.Add(1)
			if req.Header.Get("Authorization") != "Bearer synthetic-"+label {
				t.Error("wrong credential for installation")
				w.WriteHeader(401)
				return
			}
			switch req.URL.Path {
			case "/v0/auth/identity":
				io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF","display_name":"Alex"},"authentication":{"method":"pat"}}`)
			case "/v0/projects/" + id + "/stack/plan":
				body, _ := io.ReadAll(req.Body)
				if bytes.Contains(body, []byte("synthetic-provider")) {
					t.Error("plan exposed a key")
				}
				io.WriteString(w, `{"version":1,"read_set":`+validReadSetJSON+`,"changes":[{"kind":"model","slug":"smart","id":"mdl_0123456789ABCDEF","operation":"UPDATE","credential_review":[{"target":"primary","action":"replace","expected_version":1}]}]}`)
			case "/v0/projects/" + id:
				io.WriteString(w, `{"id":"`+id+`","slug":"store","name":"`+label+`",`+testProjectOwner+`"status":"active"}`)
			default:
				t.Error("unexpected request", req.URL.Path)
				w.WriteHeader(404)
			}
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	a, b := server("Alpha"), server("Beta")
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	for api, token := range map[string]string{a: "synthetic-Alpha", b: "synthetic-Beta"} {
		if err := updateAuth(filepath.Join(dir, "auth.json"), api, token, false); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte("invalid ignored file"), 0600); err != nil {
		t.Fatal(err)
	}
	first, second := t.TempDir(), t.TempDir()
	run := func(root string, env map[string]string, code int, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if got := Main(t.Context(), append(args, "--dir", root), env, os.Stdin, &out, &stderr); got != code || strings.Contains(out.String()+stderr.String(), "synthetic-") {
			t.Fatalf("%v: exit %d (want %d): %s %s", args, got, code, &out, &stderr)
		}
		return out.String() + stderr.String()
	}
	for root, api := range map[string]string{first: a, second: b} {
		run(root, nil, 0, "link", "id:"+id, "--api-url", api+"/")
		data, err := os.ReadFile(filepath.Join(root, ".aimount", "project.json"))
		if err != nil || strings.TrimSpace(string(data)) != wire(object{"project_id": id, "api_url": api}) {
			t.Fatal("wrong binding", err)
		}
	}
	for root, want := range map[string]string{first: "Alpha", second: "Beta"} {
		if out := run(root, nil, 0, "status"); !strings.Contains(out, want+" (store)") || strings.Contains(out, id) || !strings.Contains(out, "Acme (acme)") {
			t.Fatal(out)
		}
	}
	writeFiles(t, first, map[string]string{"models/smart.yaml": modelYAML})
	if got := run(first, map[string]string{"OPENAI_TEST": "synthetic-provider"}, 0, "plan"); !strings.Contains(got, "Next: aimount apply --api-url '"+a+"' --dir '"+first+"'") || !strings.Contains(got, "Verify the API") {
		t.Fatal("plan suggested an apply that cannot send the required key", got)
	}
	if got := run(first, map[string]string{"OPENAI_TEST": "synthetic-provider"}, 1, "apply", "--yes", "--json"); !strings.Contains(got, "explicit_api_required") {
		t.Fatal(got)
	}
	legacy := t.TempDir()
	writeFiles(t, legacy, map[string]string{".aimount/project.json": wire(object{"project_id": id})})
	requests.Store(0)
	if got := run(legacy, nil, 1, "status", "--api-url", a); !strings.Contains(got, "aimount link <org>/<project> --api-url '"+a+"' --dir '"+legacy+"'") {
		t.Fatal("wrong recovery target", got)
	}
	if got := run(legacy, nil, 1, "status"); !strings.Contains(got, "--api-url <url> --dir '"+legacy+"'") {
		t.Fatal("missing recovery directory", got)
	}
	run(legacy, nil, 1, "link", "id:"+id, "--yes")
	run(first, map[string]string{"SYNTHETIC_KEY": "synthetic-provider"}, 1, "model", "replace-key", "default", "--from-env", "SYNTHETIC_KEY", "--yes")
	run(first, map[string]string{"AIMOUNT_API_URL": b, "AIMOUNT_PROJECT": "id:" + id}, 1, "status")
	run(first, map[string]string{"AIMOUNT_PROJECT": "id:" + id}, 1, "status", "--api-url", b)
	if got := run(first, map[string]string{"AIMOUNT_API_URL": b}, 1, "status", "--project", "id:"+id); !strings.Contains(got, "--dir '"+first+"'") {
		t.Fatal("relink lost directory", got)
	}
	run(first, map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic-env"}, 1, "status")
	run(first, map[string]string{"AIMOUNT_PROJECT": "store"}, 1, "status")
	run(first, nil, 1, "plan", "--project", "store")
	run(first, nil, 1, "link", "store", "--json")
	run(first, nil, 1, "org", "switch", "acme")
	if requests.Load() != 0 {
		t.Fatal("invalid target reached transport")
	}
	run(legacy, nil, 0, "link", "id:"+id, "--api-url", a, "--yes")
	if got := run(legacy, nil, 0, "status"); !strings.Contains(got, "Alpha (store)") {
		t.Fatal(got)
	}
	if text := run(first, nil, 0, "status", "--project", "id:"+id, "--api-url", b); !strings.Contains(text, "Target differs") || !strings.Contains(text, a) || !strings.Contains(text, b) || !strings.Contains(text, "Beta (store)") {
		t.Fatal(text)
	}
	run(first, nil, 3, "link", "id:"+id, "--api-url", b, "--non-interactive")
	if out := run(first, nil, 0, "status"); !strings.Contains(out, "Alpha (store)") {
		t.Fatal("override rewrote binding")
	}
	run(first, nil, 0, "link", "id:"+id, "--api-url", b, "--yes")
	if out := run(first, nil, 0, "status"); !strings.Contains(out, "Beta (store)") {
		t.Fatal("same ID on other API treated as a no-op")
	}
	// A concurrent relink to the same ID on Beta invalidates the previously reviewed pair.
	dirHandle, err := openStackDirectory(first)
	if err != nil {
		t.Fatal(err)
	}
	defer dirHandle.Close()
	prior := object{"project_id": id, "api_url": a}
	if _, err := updateBinding(t.Context(), dirHandle, prior, prior); err == nil {
		t.Fatal("overwrote a concurrent API change")
	}
	if out := run(first, nil, 0, "status"); !strings.Contains(out, "Beta (store)") {
		t.Fatal("concurrent binding lost")
	}
	if raw, err := os.ReadFile(config); err != nil || string(raw) != "invalid ignored file" {
		t.Fatal("config changed", err)
	}
}

func TestAccountProjectPagesAndShortLink(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const first = `{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store",` + testProjectOwner + `"status":"active"}`
	const second = `{"id":"prj_0000000000000002","slug":"store","name":"Shop","organization_id":"org_0000000000000002","organization":{"id":"org_0000000000000002","name":"Studio","slug":"studio","other":"not-for-output"},"status":"active"}`
	var fail atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/projects":
			io.WriteString(w, `{"items":[`+first+`],"next_cursor":"two"}`)
		case "/v0/projects/prj_0000000000000002":
			io.WriteString(w, second)
		case "/v0/projects?cursor=two":
			if fail.Load() {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"code":"service_unavailable"}}`)
				return
			}
			io.WriteString(w, `{"items":[`+second+`],"next_cursor":null}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	root := t.TempDir()
	env := map[string]string{"AIMOUNT_API_URL": s.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}
	var out, stderr bytes.Buffer
	if Main(t.Context(), []string{"project", "list", "--dir", root, "--json"}, env, os.Stdin, &out, &stderr) != 0 || stderr.Len() != 0 {
		t.Fatal(&out, &stderr)
	}
	var response struct{ Result object }
	if json.Unmarshal(out.Bytes(), &response) != nil || strings.Contains(out.String(), "not-for-output") {
		t.Fatal("invalid projection", &out)
	}
	items := objects(response.Result["items"])
	if _, present := response.Result["organization_id"]; present || len(items) != 2 || obj(items[1]["organization"])["slug"] != "studio" {
		t.Fatal(response.Result)
	}
	fail.Store(true)
	r := runner{ctx: t.Context(), in: strings.NewReader("y\n"), errOut: &stderr, env: env}
	if _, err := r.run(Options{Command: "link", API: s.URL, Root: root, Project: "store"}); err == nil || strings.Contains(stderr.String(), "Link this project?") {
		t.Fatal("partial result offered as unique", err, &stderr)
	}
	if _, err := os.Stat(filepath.Join(root, ".aimount/project.json")); !os.IsNotExist(err) {
		t.Fatal("partial result created a binding")
	}
	fail.Store(false)
	for _, tc := range []struct{ slug, keys, code string }{{"unknown", "y\n", "project_not_found"}, {"store", "\x1b", "cancelled"}, {"store", "\x1b[B\n", ""}} {
		stderr.Reset()
		r := runner{ctx: t.Context(), in: strings.NewReader(tc.keys), errOut: &stderr, env: env}
		result, err := r.run(Options{Command: "link", API: s.URL, Root: root, Project: tc.slug, Yes: true})
		if tc.code != "" {
			if ce, ok := err.(*CommandError); !ok || ce.Code != tc.code {
				t.Fatal(tc.slug, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".aimount/project.json")); !os.IsNotExist(err) {
				t.Fatal("miss or cancellation changed the binding")
			}
			continue
		}
		if err != nil || result.Project["id"] != "prj_0000000000000002" || !strings.Contains(stderr.String(), "Studio (studio)") || !strings.Contains(stderr.String(), "Acme (acme)") {
			t.Fatal("did not explicitly select the second page", err, &stderr)
		}
	}

}

func TestProjectCreationOwnerAndSlugConflict(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const org = "org_0123456789ABCDEF"
	var keys []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat","project_create":true}}`)
		case "GET /v0/resolve":
			if r.URL.RawQuery != "organization=studio" {
				t.Error("unexpected owner lookup", r.URL.RawQuery)
			}
			io.WriteString(w, `{"organization":{"id":"org_0000000000000001","slug":"studio","alias":false}}`)
		case "GET /v0/organizations/org_0000000000000001":
			io.WriteString(w, `{"id":"org_0000000000000001","slug":"studio","name":"Studio","role":"developer"}`)
		case "GET /v0/organizations":
			io.WriteString(w, `{"items":[{"id":"org_0000000000000001","slug":"studio","name":"Studio","role":"developer"},{"id":"`+org+`","slug":"acme","name":"Acme","role":"administrator"}],"next_cursor":null}`)
		case "POST /v0/organizations/" + org + "/projects":
			key := r.Header.Get("Idempotency-Key")
			keys = append(keys, key)
			var body struct{ Name, Slug string }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Name != "My Store" {
				t.Error("lost display name")
			}
			if len(keys) == 1 {
				if body.Slug != "my_store" {
					t.Error("wrong default slug", body.Slug)
				}
				w.WriteHeader(409)
				io.WriteString(w, `{"error":{"code":"slug_conflict"}}`)
				return
			}
			if len(keys) == 2 {
				if body.Slug != "reserved_by_api" {
					t.Error("lost corrected slug")
				}
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"code":"slug_reserved"}}`)
				return
			}
			if body.Slug != "shop" {
				t.Error("unexpected slug")
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"id":"prj_0000000000000001","organization_id":"`+org+`","slug":"shop","name":"My Store","status":"active"}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	root := t.TempDir()
	var buf bytes.Buffer
	o := Options{Command: "project", Args: []string{"create"}, Root: root, API: s.URL}
	r := runner{ctx: t.Context(), in: strings.NewReader("My Store\n\nreserved_by_api\nshop\n"), errOut: &buf, env: map[string]string{"AIMOUNT_ACCESS_TOKEN": "synthetic"}}
	o.Organization = "studio"
	if _, err := r.run(o); err == nil {
		t.Fatal("developer role accepted")
	}
	o.Organization = ""
	o.NonInteractive = true
	if _, err := r.run(o); err == nil {
		t.Fatal("automatically selected owner in CI")
	}
	o.NonInteractive = false
	result, err := r.run(o)
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	printText(&buf, result, o)
	if len(keys) != 3 || keys[0] == "" || keys[0] == keys[1] || keys[1] == keys[2] || keys[0] == keys[2] || !strings.Contains(buf.String(), "slug is reserved") || strings.Count(buf.String(), "Project name:") != 1 || !strings.Contains(buf.String(), "aimount link acme/shop") || strings.Contains(buf.String(), "Choose Organization") {
		t.Fatal("wrong owner/creation flow", &buf)
	}
	if _, err := os.Stat(filepath.Join(root, ".aimount/project.json")); !os.IsNotExist(err) {
		t.Fatal("project create wrote binding")
	}
}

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
}

func TestQualifiedSelectorsResolveOnceBeforePointRead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const org = "org_0123456789ABCDEF"
	const id = "prj_0000000000000051"
	const owner = `"organization":{"id":"` + org + `","slug":"acme","alias":true}`
	const project = `{"id":"` + id + `","slug":"store","name":"Store",` + testProjectOwner + `"status":"active","version":9223372036854775807}`
	var points atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/v0/auth/identity":
			io.WriteString(w, `{"principal":{"user_id":"usr_0123456789ABCDEF"},"authentication":{"method":"pat"}}`)
		case "/v0/resolve?organization=old&project=shop":
			io.WriteString(w, `{`+owner+`,"project":{"id":"`+id+`","slug":"store","alias":true},"extra":"ignored"}`)
		case "/v0/resolve?organization=old&project=wrong":
			io.WriteString(w, `{`+owner+`,"project":{"id":"`+id+`","slug":"store","alias":false}}`)
		case "/v0/resolve?organization=old&project=duplicate":
			io.WriteString(w, `{`+owner+`,"project":{"id":"prj_0000000000000001","id":"`+id+`","slug":"duplicate","alias":false}}`)
		case "/v0/resolve?organization=old":
			io.WriteString(w, `{`+owner+`}`)
		case "/v0/organizations/" + org + "/projects":
			io.WriteString(w, `{"items":[`+project+`],"next_cursor":null}`)
		case "/v0/projects/" + id:
			points.Add(1)
			io.WriteString(w, project)
		default:
			t.Error("unexpected discovery request", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	run := func(code int, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		got := Main(t.Context(), append(args, "--json", "--dir", root), map[string]string{"AIMOUNT_API_URL": server.URL, "AIMOUNT_ACCESS_TOKEN": "synthetic"}, os.Stdin, &out, &stderr)
		if got != code || stderr.Len() != 0 || strings.Contains(out.String(), "ignored") {
			t.Fatal(args, got, &out, &stderr)
		}
		return out.String()
	}
	for _, slug := range []string{"wrong", "duplicate"} {
		if got := run(1, "link", "--project", "old/"+slug); !strings.Contains(got, "invalid_response") {
			t.Fatal(got)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".aimount/project.json")); !os.IsNotExist(err) {
		t.Fatal("ambiguous address published")
	}
	for _, got := range []string{run(0, "link", "--project", "old/shop"), run(0, "project", "list", "--org", "old")} {
		if !strings.Contains(got, id) || !strings.Contains(got, `"version":9223372036854775807`) {
			t.Fatal(got)
		}
	}
	if points.Load() != 1 {
		t.Fatal("unexpected point reads", points.Load())
	}
}
