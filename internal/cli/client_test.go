package cli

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
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type stackFixtureTransport func(*http.Request) (*http.Response, error)

func (f stackFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStackFailuresKeepStatusAndSafeDiagnostics(t *testing.T) {
	const path = "/v0/projects/prj_0123456789ABCDEF/stack/"
	const requestBody = `{"graph":{"credential":"synthetic_request_marker"},"read_set":{"membership_version":9007199254740993}}`
	const key = "s1.1796515200000.00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name, operation, code string
		status, exit, count   int
		unknown               bool
	}{
		{"plan validation", "plan", "validation_failed", 400, 1, 100, false},
		{"apply validation", "apply", "validation_failed", 400, 1, 100, false},
		{"plan envelope refusal", "plan", "payload_too_large", 413, 1, 0, false},
		{"apply envelope refusal", "apply", "payload_too_large", 413, 1, 0, false},
		{"stale review", "apply", "stack_read_set_conflict", 409, 2, 0, false},
		{"retry exact Apply", "apply", "idempotency_in_progress", 409, 1, 0, true},
		{"Apply request timeout", "apply", "request_timeout", 408, 1, 0, true},
		{"Apply timeout without API code", "apply", "request_failed", 408, 1, 0, true},
		{"Plan request timeout", "plan", "request_timeout", 408, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const fieldPath = "graph.tools[0].spec.contracts[1].input_schema"
			const fieldCode = "root_keyword_not_allowed"
			good := object{"path": fieldPath, "code": fieldCode, "message": "synthetic_field_message_marker"}
			fields := []any{good}
			for _, bad := range []object{
				{"path": "graph.apps[0].spec.models.synthetic_key_marker", "code": "invalid_type"},
				{"path": "graph.agents[0].spec.tools[0].slug\n\x1b[31m", "code": "unknown_reference"},
				{"path": "graph.models[999999999].slug", "code": "invalid"},
				{"path": "graph.tools[0].spec." + strings.Repeat("name.", 30) + "name", "code": "invalid"},
				{"path": "graph.models[0].slug", "code": "synthetic_code_marker"},
			} {
				fields = append(fields, bad)
			}
			for len(fields) < 100 {
				fields = append(fields, good)
			}
			fields = append(fields, object{"path": "graph.version", "code": "required"})
			responseBody := wire(object{"error": object{"code": tc.code, "message": "synthetic_response_marker", "details": object{"fields": fields}}})
			calls := 0
			c := &Client{API: "https://example.test", token: "synthetic_token", http: &http.Client{Transport: stackFixtureTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(r.Body)
				if err != nil || string(raw) != requestBody || r.Header.Get("Idempotency-Key") != key {
					t.Fatal("request identity changed")
				}
				if tc.operation == "apply" && r.GetBody != nil {
					t.Fatal("Apply transport allowed automatic replay")
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": {"1"}}, Body: io.NopCloser(strings.NewReader(responseBody))}, nil
			})}}
			_, err := c.request(context.Background(), "POST", path+tc.operation, requestBody, key)
			var apiErr *APIError
			if calls != 1 || !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Code != tc.code || apiErr.Unknown != tc.unknown || apiErr.RetryAfter != 1 {
				t.Fatal("API error or recovery classification changed", err)
			}
			count := tc.count
			if count > 0 {
				count -= 5 // Invalid fields in the bounded prefix are ignored.
			}
			for _, format := range []string{"json", "text"} {
				var stdout, stderr bytes.Buffer
				exit := printFailure(Options{Command: tc.operation, Output: format}, true, nil, err, &stdout, &stderr)
				if exit != tc.exit || strings.Contains(stdout.String()+stderr.String(), "marker") || strings.ContainsRune(stdout.String()+stderr.String(), '\x1b') {
					t.Fatal("exit or error redaction changed")
				}
				if format == "json" {
					data, err := decodeJSON(stdout.Bytes(), true)
					failure := obj(obj(data)["error"])
					details := obj(failure["details"])
					shown := list(details["fields"])
					if err != nil || stderr.Len() != 0 || !numberIs(details["status"], int64(tc.status)) || failure["code"] != tc.code || details["unknown"] != tc.unknown || len(shown) != count {
						t.Fatal("JSON error lost status, code, recovery condition or fields")
					}
					if count > 0 && (obj(shown[0])["path"] != fieldPath || obj(shown[0])["code"] != fieldCode) {
						t.Fatal("JSON error lost Tool input-schema diagnostic")
					}
				} else if stdout.Len() != 0 || strings.Count(stderr.String(), fieldPath+": root keyword not allowed") != count || strings.Contains(stderr.String(), "graph.version") {
					t.Fatal("text output did not render only bounded validated fields")
				}
			}
		})
	}
}

func TestCompactionDiagnostics(t *testing.T) {
	const path = "graph.apps[0].spec.compaction.effort"
	got := stackErrorFields(object{"details": object{"fields": []any{
		object{"path": path, "code": "invalid_effort"},
		object{"path": "graph.apps[0].spec.compaction.private_marker", "code": "invalid"},
	}}})
	if len(got) != 1 || got[0].Path != path || got[0].Code != "invalid_effort" {
		t.Fatal(got)
	}
}

func TestExplicitCAFileUsesValidatedTLS(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer s.Close()
	p := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600)
	t.Setenv("SSL_CERT_FILE", p)
	c := newClient(s.URL, "synthetic")
	if _, e := c.request(context.Background(), "GET", "/test", "", ""); e != nil {
		t.Fatal("explicit trusted CA refused", e)
	}
}

func TestApplyTransportCannotReplayOnReusedConnection(t *testing.T) {
	var writes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stack/apply") {
			io.ReadAll(r.Body)
			if writes.Add(1) == 1 {
				conn, _, e := w.(http.Hijacker).Hijack()
				if e != nil {
					t.Error(e)
				} else {
					conn.Close()
				}
				return
			}
			w.Write([]byte(`{"version":1,"changed":false,"resources":[]}`))
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	if _, e := c.request(context.Background(), "GET", "/warm", "", ""); e != nil {
		t.Fatal(e)
	}
	_, e := c.request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/apply", "{}", "s1.original")
	if e == nil || writes.Load() != 1 {
		t.Fatalf("apply replayed automatically: writes=%d error=%v", writes.Load(), e)
	}
}

func TestInteractiveRevokeFailsClosed(t *testing.T) {
	const runtimePath = "/v0/projects/prj_0000000000000001/apps/app_0000000000000001/runtime-credentials"
	const app = "app_0000000000000001"
	const item = `{"id":"0000000000000001","name":"backend","app_id":"` + app + `","created_at":"2026-11-01T00:00:00Z"}`
	runtimePage := func(row string) string { return `{"items":[` + row + `],"next_cursor":null}` }
	for _, tc := range []struct{ label, group, first, next, code string }{
		{"revoked-only", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"revoked_at":"2026-11-02T00:00:00Z"}`), "", "credential_not_found"},
		{"multiple-pages", apiKeys, strings.Replace(runtimePage(item), "null", `"next"`, 1), runtimePage(item), "invalid_response"},
		{"wrong-app", apiKeys, runtimePage(strings.Replace(item, app, "app_0000000000000002", 1)), "", "invalid_response"},
		{"bad-later-page", apiKeys, strings.Replace(runtimePage(item), "null", `"next"`, 1), `{}`, "invalid_response"},
		{"duplicate-field", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"name":"different"}`), "", "invalid_response"},
		{"webhook-no-match", webhookSecrets, `{"items":[]}`, "", "credential_not_found"},
		{"webhook-ambiguous", webhookSecrets, `{"items":[` + item + `,` + item + `]}`, "", "invalid_response"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			path := runtimePath
			if tc.group == webhookSecrets {
				path = strings.Replace(runtimePath, "runtime-credentials", "tool-secrets", 1)
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != path {
					t.Errorf("unexpected %s %s; ambiguous or invalid inventory must not mutate", r.Method, r.URL.Path)
					w.WriteHeader(404)
					return
				}
				if r.URL.Query().Get("cursor") == "next" {
					io.WriteString(w, tc.next)
				} else {
					io.WriteString(w, tc.first)
				}
			}))
			defer s.Close()
			o := Options{Command: tc.group, Args: []string{"revoke"}}
			r := runner{ctx: t.Context(), in: strings.NewReader("1\n"), errOut: io.Discard}
			_, err := r.manageAppCredentials(newClient(s.URL, "synthetic"), o, "prj_0000000000000001", app)
			var code string
			switch e := err.(type) {
			case *APIError:
				code = e.Code
			case *CommandError:
				code = e.Code
			}
			if code != tc.code {
				t.Fatal("wrong revoke outcome", err)
			}
		})
	}
}

func TestOptionsAndNormalization(t *testing.T) {
	o, err := parseOptions([]string{"--dir", ".", "plan", "--api-url", "https://API.example:443/base/", "--project", "id:prj_0000000000000001", "--json"}, map[string]string{"AIMOUNT_API_URL": ""}, true)
	if err != nil || o.API != "https://api.example/base" || !o.NonInteractive {
		t.Fatal(o, err)
	}
	for _, url := range []string{"https://user:pass@host.test", "https://host.test?q=x", "http://host.test", "https://host.test/#fragment", "https://host.test\\x"} {
		if _, err := normalizeAPI(url); err == nil {
			t.Errorf("accepted %s", url)
		}
	}
	if _, err := parseOptions([]string{"plan"}, map[string]string{"AIMOUNT_API_URL": ""}, false); err == nil {
		t.Fatal("empty env accepted")
	}
	if _, e := parseOptions([]string{"help", "--https://user:synthetic-private@host.invalid/?secret=x"}, nil, false); e == nil || strings.Contains(e.Error(), "synthetic-private") {
		t.Fatal("secret-bearing option diagnostic disclosed")
	}
}

func TestURLNormalizationAndUnicodeWhitespace(t *testing.T) {
	for _, tc := range [][2]string{{"https://API.example:443/a/../base/", "https://api.example/base"}, {"HTTPS://API.example/base/", "https://api.example/base"}, {"https://host.test/a/%2e%2e/base", "https://host.test/base"}} {
		got, e := normalizeAPI(tc[0])
		if e != nil || got != tc[1] {
			t.Errorf("normalization %s: %s %v", tc[0], got, e)
		}
	}
	if _, e := normalizeAPI("https://host.test/\u00a0path"); e == nil {
		t.Fatal("unicode whitespace URL accepted")
	}
}

func TestAPIHostnameAndNumericPortCanonicalization(t *testing.T) {
	for _, tc := range [][2]string{{"https://example.com:0443/", "https://example.com"}, {"http://localhost:00080/base/", "http://localhost/base"}, {"https://bücher.example/", "https://xn--bcher-kva.example"}, {"https://BÜCHER.example:00444/base/", "https://xn--bcher-kva.example:444/base"}} {
		got, e := normalizeAPI(tc[0])
		if e != nil || got != tc[1] {
			t.Errorf("API canonicalization %s: got %s %v", tc[0], got, e)
		}
	}
}

func TestAPIIPv6CanonicalizationAndEncodedHostnameRejection(t *testing.T) {
	for _, tc := range [][2]string{
		{"https://[0:0:0:0:0:0:0:1]/", "https://[::1]"},
		{"http://[0:0:0:0:0:0:0:1]/base/", "http://[::1]/base"},
		{"https://[2001:0db8:0:0:0:ff00:0042:8329]/", "https://[2001:db8::ff00:42:8329]"},
		{"https://[::ffff:192.0.2.128]/", "https://[::ffff:c000:280]"},
		{"https://[0:0:0:0:0:ffff:c000:0280]/", "https://[::ffff:c000:280]"},
		{"https://[0:0:0:0:0:ffff:192.0.2.1]", "https://[::ffff:c000:201]"},
	} {
		got, e := normalizeAPI(tc[0])
		if e != nil || got != tc[1] {
			t.Errorf("canonical host mismatch %s: %s %v", tc[0], got, e)
		}
	}
	for _, u := range []string{"https://%65xample.com/", "https://%62%C3%BCcher.example/base%2Fpart/", "https://%C3%BC.example"} {
		if _, err := normalizeAPI(u); err == nil {
			t.Errorf("encoded hostname accepted %s", u)
		}
	}
	for _, u := range []string{"https://exa%25mple.com/", "https://exa%2fmple.com/", "https://exa%40mple.com/", "https://exa%3ample.com/", "https://exa%20mple.com/", "https://exa%00mple.com/", "https://%2565xample.com/", "https://%5b%3a%3a1%5d/", "https://[fe80::1%25en0]/", "https://exa%23mple.com/", "https://exa%3fmple.com/", "https://exa%5cmple.com/", "https://exa%09mple.com/", "https://exa%FFmple.com/"} {
		if _, e := normalizeAPI(u); e == nil {
			t.Errorf("unsafe encoded hostname accepted %s", u)
		}
	}
}

func TestAPINumericIPv4AliasesAndInvalidNumericHosts(t *testing.T) {
	for _, tc := range [][2]string{{"https://127.1", "https://127.0.0.1"}, {"http://127.1", "http://127.0.0.1"}, {"https://0177.0.0.1", "https://127.0.0.1"}, {"https://0x7f.1", "https://127.0.0.1"}, {"https://2130706433", "https://127.0.0.1"}, {"https://127.0.0.01", "https://127.0.0.1"}, {"https://127.0.1", "https://127.0.0.1"}, {"https://127.1.", "https://127.0.0.1"}, {"https://1.2.65535", "https://1.2.255.255"}, {"http://0x7f000001", "http://127.0.0.1"}, {"https://127.0.0.0x1", "https://127.0.0.1"}} {
		if _, e := normalizeAPI(tc[0]); e == nil {
			t.Errorf("ambiguous numeric host accepted %s", tc[0])
		}
	}
	for _, u := range []string{"https://127.0.0.1", "http://127.0.0.1", "https://192.0.2.128"} {
		if got, err := normalizeAPI(u); err != nil || got != u {
			t.Errorf("ordinary IPv4 rejected %s: %s %v", u, got, err)
		}
	}
	for _, u := range []string{"https://256.0.0.1", "https://1.2.3.4.5", "https://example.1", "https://example.0x1", "https://example.09", "https://1.2.3.09", "https://4294967296"} {
		if _, e := normalizeAPI(u); e == nil {
			t.Errorf("invalid numeric host accepted %s", u)
		}
	}
}

func TestAPINumericOverflowAndForbiddenDecodedDomain(t *testing.T) {
	for _, u := range []string{"https://0x100000000", "https://example.0x100000000", "https://exa%7cmple.com", "https://exa%5em ple.com", "https://exa%3cmple.com", "https://exa%3emple.com", "http://[::ffff:127.0.0.1]"} {
		if _, e := normalizeAPI(u); e == nil {
			t.Errorf("invalid canonical hostname accepted %s", u)
		}
	}
}

func TestAPINonnumericHexPrefixedDNSNames(t *testing.T) {
	for _, u := range []string{"https://api.0xgateway", "https://api.0xgateway.", "https://0xservice", "https://api.0x12g"} {
		if got, err := normalizeAPI(u); err != nil || got != u {
			t.Errorf("nonnumeric DNS rejected: %s got=%s err=%v", u, got, err)
		}
	}
	for _, u := range []string{"https://0x7f", "https://api.0x1", "https://0xffffffffffffffffffffffff", "https://api.0xffffffffffffffffffffffff"} {
		if _, err := normalizeAPI(u); err == nil {
			t.Errorf("numeric hex host accepted: %s", u)
		}
	}
}

const validReadSetJSON = `{"resources":[{"kind":"model","id":"mdl_0123456789ABCDEF","etag":"\"original-etag\""}],"bindings":[{"kind":"model","slug":"smart","id":"mdl_0123456789ABCDEF"}],"membership_incarnation":"00000000-0000-4000-8000-000000000001","membership_version":1,"membership_access_epoch":0,"project_lifecycle_epoch":0,"storage_dependency_digest":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","credentials":[{"kind":"model","id":"","slug":"new_model","target":"primary","version":0}]}`

func TestPlanReadSetValidatesAndProjectsConsumedShape(t *testing.T) {
	valid, e := decodeJSON([]byte(validReadSetJSON), false)
	if e != nil {
		t.Fatal(e)
	}
	readSet := obj(valid)
	expected := wire(readSet)
	readSet["future_secret"] = "synthetic-private"
	for _, field := range []string{"resources", "bindings", "credentials"} {
		for _, v := range list(readSet[field]) {
			obj(v)["future_secret"] = "synthetic-private"
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, wire(object{"version": 1, "read_set": readSet, "changes": []any{}}))
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	plan, e := c.request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
	if e != nil || wire(plan["read_set"]) != expected || strings.Contains(wire(plan), "synthetic-private") {
		t.Fatal("unsafe or changed read-set projection", e)
	}
	mutations := []func(object){
		func(m object) { delete(m, "resources") }, func(m object) { m["credentials"] = nil }, func(m object) { m["bindings"] = object{} },
		func(m object) { m["membership_version"] = json.Number("0") }, func(m object) { m["membership_access_epoch"] = json.Number("-1") }, func(m object) { m["project_lifecycle_epoch"] = json.Number("1.0000000000000001") },
		func(m object) { m["membership_incarnation"] = object{"private": "synthetic-private"} },
		func(m object) { delete(m, "storage_dependency_digest") },
		func(m object) { m["storage_dependency_digest"] = "synthetic-private" },
		func(m object) { obj(list(m["resources"])[0])["id"] = "tol_0123456789ABCDEF" }, func(m object) { obj(list(m["resources"])[0])["etag"] = "" },
		func(m object) { obj(list(m["bindings"])[0])["slug"] = "INVALID" }, func(m object) { obj(list(m["credentials"])[0])["version"] = json.Number("-1") },
		func(m object) { obj(list(m["credentials"])[0])["target"] = "INVALID" },
		// Tool webhooks carry no credentials; only Model Connection credentials are reviewed.
		func(m object) {
			obj(list(m["credentials"])[0])["kind"] = "tool"
			obj(list(m["credentials"])[0])["id"] = "tol_0123456789ABCDEF"
		},
	}
	for i, mutate := range mutations {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			v, e := decodeJSON([]byte(validReadSetJSON), false)
			if e != nil {
				t.Fatal(e)
			}
			m := obj(v)
			mutate(m)
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, wire(object{"version": 1, "read_set": m, "changes": []any{}}))
			}))
			defer s.Close()
			_, e = newClient(s.URL, "synthetic").request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
			if e == nil || strings.Contains(e.Error(), "synthetic-private") {
				t.Fatal("malformed read-set accepted or disclosed", e)
			}
		})
	}
}

func TestPlanProjectsEndpointReviewAndRedactsEnvAddresses(t *testing.T) {
	const hidden = `{"url_source":"env","url":"https://synthetic-private.invalid/tools"}`
	const literal = `{"url_source":"value","url":"https://public.example.test/tools"}`
	const redacted = `{"url_source":"value"}`
	const changed = `,"env_endpoint_changed":true`
	for _, tc := range []struct {
		name, before, after, marker, want string
		literalVisible                    bool
	}{
		{"changed", hidden, hidden, changed, "effective env-backed address changed", false},
		{"env to value", hidden, redacted, changed, `Webhook URL: environment → literal (redacted)`, false},
		{"value to env", redacted, hidden, changed, `Webhook URL: literal (redacted) → environment`, false},
		{"raw mixed response", hidden, literal, changed, "effective env-backed address changed", false},
		{"source only", hidden, redacted, "", `Webhook URL: environment → literal (redacted)`, false},
		{"literal only", literal, `{"url_source":"value","url":"https://next.example.test/tools"}`, "", "https://public.example.test/tools", true},
		{"incomplete literal only", literal, redacted, "", "", false},
		{"invalid marker", hidden, hidden, `,"env_endpoint_changed":"synthetic-private"`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, `{"version":1,"read_set":`+validReadSetJSON+`,"changes":[{"kind":"app","slug":"portal","operation":"UPDATE","before":{"tool_endpoint":`+tc.before+`},"after":{"tool_endpoint":`+tc.after+`}`+tc.marker+`}]}`)
			}))
			defer s.Close()
			plan, err := newClient(s.URL, "synthetic").request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
			if tc.want == "" {
				if err == nil || strings.Contains(err.Error(), "synthetic-private") {
					t.Fatal("accepted or disclosed malformed endpoint marker", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, text := wire(plan), semantic(plan, false)
			if strings.Contains(body+text, "synthetic-private") || !strings.Contains(text, tc.want) || strings.Contains(body, `"env_endpoint_changed":true`) != (tc.marker == changed) || strings.Contains(body+text, "public.example.test") != tc.literalVisible {
				t.Fatal("wrong endpoint review", body, text)
			}
		})
	}
}

func TestReadSetLosslessInt64Bounds(t *testing.T) {
	for _, literal := range []string{"9223372036854775807", "9223372036854775808"} {
		v, e := decodeJSON([]byte(validReadSetJSON), false)
		if e != nil {
			t.Fatal(e)
		}
		m := obj(v)
		m["membership_version"] = json.Number(literal)
		out, e := projectReadSet(m)
		if literal == "9223372036854775807" {
			if e != nil || out["membership_version"] != json.Number(literal) {
				t.Fatal("valid int64 read-set changed or rejected", e)
			}
		} else if e == nil {
			t.Fatal("int64 overflow accepted")
		}
	}
}

func TestTransportRefusesRedirectAndUnknownApply(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Location", "/secret")
		w.WriteHeader(307)
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	_, err := c.request(context.Background(), "POST", "/v0/projects/prj_0000000000000001/stack/apply", "{}", "original")
	a, ok := err.(*APIError)
	if !ok || !a.Unknown || a.Code != "redirect_refused" || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestResponseProjectionAndServerTime(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Origin") != "" {
			t.Error("browser headers")
		}
		w.Header().Set("Date", "Mon, 05 Oct 2026 00:00:00 GMT")
		w.Write([]byte(`{"version":1,"changed":false,"resources":[],"future_secret":"never-output"}`))
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	if _, err := c.serverTime(); err == nil {
		t.Fatal("missing Date accepted")
	}
	v, err := c.request(context.Background(), "POST", "/v0/projects/prj_0000000000000001/stack/apply", "{}", "original")
	if err != nil || strings.Contains(wire(v), "never-output") {
		t.Fatal(v, err)
	}
	if _, err := c.serverTime(); err != nil {
		t.Fatal(err)
	}
}

func TestConsumedResponseShapesAreTolerantAndPrivate(t *testing.T) {
	for _, tc := range []struct {
		path, body, want string
	}{
		{"/v0/projects/prj_0123456789ABCDEF", `{"id":"prj_0123456789ABCDEF","slug":"example_project","name":"Safe Project","organization_id":"org_0123456789ABCDEF","organization":{"id":"org_0123456789ABCDEF","name":"Acme","slug":"acme","extra":"never-output"},"status":"active","future_secret":"never-output"}`, `{"id":"prj_0123456789ABCDEF","name":"Safe Project","organization":{"id":"org_0123456789ABCDEF","name":"Acme","slug":"acme"},"organization_id":"org_0123456789ABCDEF","slug":"example_project","status":"active"}`},
		{"/v0/projects/prj_0123456789ABCDEF", `{"id":"prj_0000000000000001","slug":"example_project","name":"Safe Project","status":"active"}`, ""},
		{"/v0/projects/prj_0123456789ABCDEF", `{"id":"prj_0123456789ABCDEF","name":"example_project","display_name":"Safe Project","status":"active"}`, ""},
		{"/v0/projects", `{"items":[{"id":"prj_0123456789ABCDEF","slug":"store","name":"Store",` + testProjectOwner + `"status":"active","version":9223372036854775808}],"next_cursor":null}`, ""},
		{"/v0/organizations", `{"items":[{"id":"org_0123456789ABCDEF","slug":"example_org","name":"Safe Organization","future_secret":"never-output"}],"next_cursor":null}`, `{"items":[{"id":"org_0123456789ABCDEF","name":"Safe Organization","slug":"example_org"}],"next_cursor":null}`},
		{"/v0/organizations", `{"items":[]}`, ""},
		{"/v0/organizations", `{"items":[],"next_cursor":""}`, ""},
		{"/v0/auth/identity", `{"principal":{"type":"user","user_id":"usr_0123456789ABCDEF","display_name":{"private":"never-output"}},"authentication":{"method":"pat"}}`, ""},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(tc.body)) }))
		c := newClient(s.URL, "synthetic")
		v, e := c.request(context.Background(), "GET", tc.path, "", "")
		s.Close()
		if tc.want == "" && e == nil {
			t.Errorf("invalid response accepted %s", tc.path)
		}
		if tc.want != "" && (e != nil || wire(v) != tc.want) {
			t.Errorf("bad projection %s: %v %s", tc.path, e, wire(v))
		}
	}
}

func TestExportAndPlanDropUnknownOperationalFields(t *testing.T) {
	for _, path := range []string{"/v0/projects/prj_0123456789ABCDEF/stack", "/v0/projects/prj_0123456789ABCDEF/stack/plan"} {
		spec := `{"name":"Safe","enabled":true,"current_contract":"v1","future_secret":"never-output","contracts":[{"name":"v1","description":"Safe","type":"server_webhook","input_schema":{"type":"object","additionalProperties":false},"output_schema":{},"webhook":{"url_source":"env","url":"https://private.invalid/never-output","auth":"bearer_token","timeout_seconds":10,"token":"never-output"}}]}`
		app := `{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"env","url":"https://private.invalid/never-output","secret":"never-output"}}`
		body := `{"version":1,"models":[],"agents":[],"apps":[{"slug":"product","spec":` + app + `}],"tools":[{"slug":"lookup","spec":` + spec + `}]}`
		method := "GET"
		if strings.HasSuffix(path, "/plan") {
			method = "POST"
			body = `{"version":1,"read_set":` + validReadSetJSON + `,"changes":[{"kind":"tool","slug":"lookup","operation":"CREATE","after":` + spec + `},{"kind":"app","slug":"product","operation":"CREATE","after":` + app + `}]}`
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		c := newClient(s.URL, "synthetic")
		var v any
		var e error
		if method == "GET" {
			v, e = c.stack(context.Background(), "prj_0123456789ABCDEF")
		} else {
			v, e = c.request(context.Background(), method, path, "{}", "")
		}
		s.Close()
		if e != nil || strings.Contains(wire(v), "never-output") {
			t.Fatal("operational response disclosed", e)
		}
	}
}

func remoteSpecResponse(t *testing.T, kind, spec, field string) (object, error) {
	t.Helper()
	v, err := decodeJSON([]byte(spec), false)
	if err != nil {
		t.Fatal(err)
	}
	body := object{"version": 1, "models": []any{}, "tools": []any{}, "agents": []any{}, "apps": []any{}}
	body[kind+"s"] = []any{object{"slug": "safe", "spec": v}}
	if field != "" {
		readSet, _ := decodeJSON([]byte(validReadSetJSON), false)
		body = object{"version": 1, "read_set": readSet, "changes": []any{object{"kind": kind, "slug": "safe", "operation": "UPDATE", field: v}}}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, wire(body)) }))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	defer c.http.CloseIdleConnections()
	if field == "" {
		g, err := c.stack(context.Background(), "prj_0123456789ABCDEF")
		if err != nil {
			return nil, err
		}
		return obj(g.group(kind)[0]["spec"]), nil
	}
	plan, err := c.request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
	if err != nil {
		return nil, err
	}
	return obj(objects(plan["changes"])[0][field]), nil
}

func TestRemoteSpecProjectionPreservesConsumedValues(t *testing.T) {
	for _, tc := range []struct {
		name, kind, spec, want string
		complete               bool
	}{
		{"model", "model",
			`{"name":" Safe ","description":"line\r\nnext","limits":{"context_window_tokens":9007199254740991,"max_output_tokens":1e3,"future_secret":"never-output"},"capabilities":{"input_modalities":["file","text","image"],"output_modalities":["text"],"future_secret":"never-output"},"connections":[{"slug":"z","credentials":{"mode":"api_key","key":"never-output"},"enabled":false,"route_weight":2e0,"provider":" provider ","base_url":"https://example.test/"},{"slug":"a","credentials":{"mode":"none"}}],"enabled":true,"instruction":"ignored","future_secret":"never-output"}`,
			`{"name":" Safe ","description":"line\r\nnext","limits":{"context_window_tokens":9007199254740991,"max_output_tokens":1e3},"capabilities":{"input_modalities":["file","text","image"],"output_modalities":["text"]},"connections":[{"slug":"z","credentials":{"mode":"api_key"},"enabled":false,"route_weight":2e0,"provider":" provider ","base_url":"https://example.test/"},{"slug":"a","credentials":{"mode":"none"}}]}`, true},
		{"tool schemas and webhook settings drop destinations", "tool",
			`{"name":"Lookup","contracts":[{"name":"2","type":"client","input_schema":{"future_keyword":{"const":9007199254740993}},"output_schema":{"const":1e400,"examples":["1e400"]},"future_secret":"never-output"},{"name":"1","type":"server_webhook","input_schema":{},"output_schema":{},"webhook":{"url_source":"env","url":{"private":"never-output"},"auth":"bearer_token","timeout_seconds":3e1,"invocation_name":" raw ","token":"never-output"}},{"name":"value","type":"server_webhook","input_schema":{},"output_schema":{},"webhook":{"timeout_seconds":1}}]}`,
			`{"name":"Lookup","contracts":[{"name":"2","type":"client","input_schema":{"future_keyword":{"const":9007199254740993}},"output_schema":{"const":1e400,"examples":["1e400"]}},{"name":"1","type":"server_webhook","input_schema":{},"output_schema":{},"webhook":{"timeout_seconds":3e1,"invocation_name":" raw "}},{"name":"value","type":"server_webhook","input_schema":{},"output_schema":{},"webhook":{"timeout_seconds":1}}]}`, true},
		{"app value tool endpoint", "app",
			`{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"value","url":"https://example.test/tools","future_secret":"never-output"}}`,
			`{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"value","url":"https://example.test/tools"}}`, true},
		{"app env tool endpoint omits URL", "app",
			`{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"env","url":"https://private.invalid/never-output"}}`,
			`{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"env"}}`, true},
		{"agent tool refs drop removed fields", "agent",
			`{"name":"Support","instruction":" raw\r\ntext\n\n","models":[{"name":"z","id":"never-output"}],"tools":[{"slug":"z","contract":"1"},{"slug":"a"}],"policies":[{"name":"p","future_secret":"never-output"}],"future_secret":"never-output"}`,
			`{"name":"Support","instruction":" raw\r\ntext\n\n","tools":[{"slug":"z","contract":"1"},{"slug":"a"}]}`, true},
		{"app local keys sort sets and limits and drop IDs", "app",
			`{"name":" Safe ","models":{"fast":{"model":{"id":"mdl_0123456789ABCDEF","slug":"economy","future_secret":"never-output"},"future_secret":"never-output"}},"default_model":"fast","agents":{"main":{"agent":{"id":"agt_0123456789ABCDEF","slug":"main_assistant"},"storages":[{"id":"sto_0123456789ABCDEF","slug":"zeta"},{"slug":"alpha"}],"memory":"read_write","future_secret":"never-output"},"form":{"agent":{"slug":"main_assistant"},"models":["fast"],"default_model":"fast","storages":[]}},"quotas":{"messages":{"agents":["main","form"],"metric":"requests","period":"30d","future_secret":"never-output"}},"default_plan":"free","plans":{"free":{"name":"Free","archived":false,"agents":{"main":{"input":false,"models":{"allowed":["fast"],"future_secret":"never-output"},"default_model":"fast","tools":{"allowed":[{"id":"tol_0123456789ABCDEF","slug":"z"},{"slug":"a"}]},"memory":"read"}},"limits":{"messages":9007199254740991}},"pro":{}},"description":{"private":"never-output"},"type":"never-output"}`,
			`{"name":" Safe ","models":{"fast":{"model":{"slug":"economy"}}},"default_model":"fast","agents":{"main":{"agent":{"slug":"main_assistant"},"storages":[{"slug":"alpha"},{"slug":"zeta"}],"memory":"read_write"},"form":{"agent":{"slug":"main_assistant"},"models":["fast"],"default_model":"fast","storages":[]}},"quotas":{"messages":{"agents":["form","main"],"metric":"requests","period":"30d"}},"default_plan":"free","plans":{"free":{"name":"Free","agents":{"main":{"input":false,"models":{"allowed":["fast"]},"default_model":"fast","tools":{"allowed":[{"slug":"a"},{"slug":"z"}]},"memory":"read"}},"limits":{"messages":9007199254740991}},"pro":{}}}`, true},
		{"empty model", "model", `{}`, `{}`, false},
		{"empty tool", "tool", `{}`, `{}`, false},
		{"empty agent", "agent", `{}`, `{}`, false},
		{"retired agent name is not an alias", "agent", `{"display_name":"Legacy","tools":[]}`, `{"tools":[]}`, false},
		{"empty app", "app", `{}`, `{}`, false},
		{"missing agent tools", "agent", `{"models":[]}`, `{}`, false},
		{"missing app display", "app", `{"models":{},"agents":{}}`, `{"models":{},"agents":{}}`, false},
		{"missing app models", "app", `{"name":"Safe","agents":{}}`, `{"name":"Safe","agents":{}}`, false},
		{"missing app agents", "app", `{"name":"Safe","models":{}}`, `{"name":"Safe","models":{}}`, false},
	} {
		for _, field := range []string{"", "before", "after"} {
			t.Run(tc.name+"/"+field, func(t *testing.T) {
				out, err := remoteSpecResponse(t, tc.kind, tc.spec, field)
				if field == "" && !tc.complete {
					if err == nil {
						t.Fatal("incomplete export accepted")
					}
					return
				}
				want, _ := decodeJSON([]byte(tc.want), false)
				if err != nil || wire(out) != wire(want) {
					t.Fatalf("projection changed: %v\ngot  %s\nwant %s", err, wire(out), wire(want))
				}
			})
		}
	}
}

func TestRemoteSpecRejectsMalformedConsumedFieldsInExportAndPlan(t *testing.T) {
	for _, tc := range []struct{ kind, spec string }{
		{"model", `null`},
		{"model", `{"connections":[],"name":null}`},
		{"model", `{"connections":[],"description":42}`},
		{"model", `{"connections":[],"instruction":false}`},
		{"model", `{"connections":[],"current_contract":{}}`},
		{"model", `{"connections":[],"enabled":null}`},
		{"model", `{"connections":[],"limits":null}`},
		{"model", `{"connections":[],"limits":{"context_window_tokens":1}}`},
		{"model", `{"connections":[],"limits":{"context_window_tokens":1,"max_output_tokens":2}}`},
		{"model", `{"connections":[],"limits":{"context_window_tokens":9007199254740992,"max_output_tokens":1}}`},
		{"model", `{"connections":[],"capabilities":null}`},
		{"model", `{"connections":[],"capabilities":{"input_modalities":[],"output_modalities":["text"]}}`},
		{"model", `{"connections":[],"capabilities":{"input_modalities":["image"],"output_modalities":["text"]}}`},
		{"model", `{"connections":[],"capabilities":{"input_modalities":["text","text"],"output_modalities":["text"]}}`},
		{"model", `{"connections":[],"capabilities":{"input_modalities":["text"],"output_modalities":[]}}`},
		{"model", `{"connections":[],"capabilities":{"input_modalities":["text"],"output_modalities":["image"]}}`},
		{"model", `{"connections":{}}`},
		{"model", `{"connections":[null]}`},
		{"model", `{"connections":[{"slug":"INVALID","credentials":{"mode":"none"}}]}`},
		{"model", `{"connections":[{"slug":"safe","credentials":{"mode":"unknown"}}]}`},
		{"model", `{"connections":[{"slug":"safe","credentials":{"mode":"none"},"enabled":0}]}`},
		{"model", `{"connections":[{"slug":"safe","credentials":{"mode":"none"},"route_weight":1.0000000000000001}]}`},
		{"model", `{"connections":[{"slug":"safe","credentials":{"mode":"none"},"route_weight":0}]}`},
		{"model", `{"connections":[{"slug":"safe","credentials":{"mode":"none"},"provider":{}}]}`},
		{"tool", `{"contracts":null}`},
		{"tool", `{"contracts":[null]}`},
		{"tool", `{"contracts":[{"name":"INVALID","type":"client","input_schema":{},"output_schema":{}}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"unknown","input_schema":{},"output_schema":{}}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"client","input_schema":null,"output_schema":{}}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"client","input_schema":{},"output_schema":true}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"client","input_schema":{},"output_schema":{},"webhook":null}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"client","input_schema":{},"output_schema":{},"webhook":{}}]}`},
		{"tool", `{"contracts":[{"name":"1","type":"client","input_schema":{},"output_schema":{},"webhook":{"timeout_seconds":31}}]}`},
		{"agent", `{"tools":null}`},
		{"agent", `{"name":"Support Agent","tools":[{"name":"lookup"}]}`},
		{"agent", `{"tools":[{"slug":"INVALID"}]}`},
		{"agent", `{"tools":[{"slug":"safe","contract":null}]}`},
		{"app", `{"name":" ","models":{},"agents":{}}`},
		{"app", `{"name":"Safe","models":{},"agents":null}`},
		{"app", `{"name":"Safe","models":{},"agents":[{"slug":"main"}]}`},
		{"app", `{"name":"Safe","models":[],"agents":{}}`},
		{"app", `{"name":"Safe","models":{"Fast":{"model":{"slug":"m"}}},"agents":{}}`},
		{"app", `{"name":"Safe","models":{"fast":{"model":{"id":"mdl_0123456789ABCDEF"}}},"agents":{}}`},
		{"app", `{"name":"Safe","models":{},"default_model":7,"agents":{}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"compaction":null}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"compaction":{}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"compaction":{"model":""}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"compaction":{"effort":"turbo"}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"compaction":{"model":null,"effort":"low"}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"models":[]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"models":["fast","fast"]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"storages":[{"slug":"s"},{"slug":"s"}]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{"main":{"agent":{"slug":"a"},"memory":{"items":[]}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"agents":{"main":{"memory":"write"}}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":null}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"name":" "}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"quotas":{"q":{"metric":"cost_usd","period":"1h"}},"plans":{"p":{"limits":{"q":0}}}}`},
		{"app", `{"name":"Safe","models":{"x":{"model":{"slug":"m"},"pricing":{"multiplier":1}}},"agents":{}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"quotas":{"q":{"metric":"requests","period":"1h","agents":[]}}}`},
		{"model", `{"connections":[],"cost":{"input":1,"output":"0"}}`},
		{"model", `{"connections":[],"effort":{"allowed":["low","high"]}}`},
		{"model", `{"connections":[],"limits":{"context_window_tokens":128,"max_output_tokens":64,"min_output_tokens":65}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"agents":{"main":{"input":"false"}}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"agents":{"main":{"models":{"allowed":[]}}}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"agents":{"main":{"tools":{"allowed":null}}}}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"limits":[{"agents":["main"],"requests":0,"period":"1m"}]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"limits":[{"agents":["main"],"requests":1,"period":"31d"}]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"plans":{"p":{"limits":[{"agents":[],"requests":1,"period":"1m"}]}}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"tool_endpoint":null}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url":"https://example.test/tools"}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"value"}}`},
		{"app", `{"name":"Safe","models":{},"agents":{},"tool_endpoint":{"url_source":"other","url":"https://example.test/tools"}}`},
	} {
		for _, field := range []string{"", "before", "after"} {
			t.Run(tc.kind+"/"+tc.spec+"/"+field, func(t *testing.T) {
				if _, err := remoteSpecResponse(t, tc.kind, tc.spec, field); err == nil {
					t.Fatal("malformed consumed spec accepted")
				}
			})
		}
	}
}

func TestRemoteModelConnectionOptionsInExportAndPlan(t *testing.T) {
	const spec = `{"name":"Safe","limits":{"context_window_tokens":8192,"max_output_tokens":1024},"capabilities":{"input_modalities":["text"],"output_modalities":["text"]},"connections":[{"slug":"safe","name":"Safe","model":"test","credentials":{"mode":"none"},"base_url":"https://provider.example/v1","provider":"openai_compatible","api":"chat_completions","thinking":"disabled","output_token_parameter":"max_tokens"}]}`
	for _, field := range []string{"", "before", "after"} {
		if _, err := remoteSpecResponse(t, "model", spec, field); err != nil {
			t.Fatal("valid Connection options rejected", field, err)
		}
		for from, to := range map[string]string{
			`"disabled"`:          `"enabled"`,
			`"max_tokens"`:        `"max_completion_tokens"`,
			`"chat_completions"`:  `"responses"`,
			`"openai_compatible"`: `"openai"`,
		} {
			if _, err := remoteSpecResponse(t, "model", strings.Replace(spec, from, to, 1), field); err == nil {
				t.Errorf("invalid Connection option accepted: field=%q changed %s to %s", field, from, to)
			}
		}
	}
}

func TestExportRefusesMalformedConsumedConnections(t *testing.T) {
	for _, connections := range []string{`null`, `[null]`, `[42]`, `[{"slug":"primary","credentials":{"mode":"api_key"},"enabled":"false"}]`} {
		body := `{"version":1,"models":[{"slug":"smart","spec":{"name":"Smart","connections":` + connections + `}}],"tools":[],"agents":[],"apps":[]}`
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		c := newClient(s.URL, "synthetic")
		_, e := c.stack(context.Background(), "prj_0123456789ABCDEF")
		s.Close()
		if e == nil {
			t.Error("malformed consumed Connections accepted")
		}
	}
}

func TestExportRefusesMalformedConsumedBoundsAndLifecycle(t *testing.T) {
	for _, extra := range []string{`"archived":"false",`, `"archived":{},`} {
		body := `{"version":1,"models":[{"slug":"smart",` + extra + `"spec":{"name":"Smart","connections":[]}}],"tools":[],"agents":[],"apps":[]}`
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		c := newClient(s.URL, "synthetic")
		_, e := c.stack(context.Background(), "prj_0123456789ABCDEF")
		s.Close()
		if e == nil {
			t.Error("malformed lifecycle accepted")
		}
	}
	for _, extra := range []string{`"limits":{"context_window_tokens":{"private":"secret"},"max_output_tokens":1},`, `"capabilities":{"input_modalities":["unknown"],"output_modalities":["text"]},`} {
		body := `{"version":1,"models":[{"slug":"smart","spec":{"name":"Smart",` + extra + `"connections":[]}}],"tools":[],"agents":[],"apps":[]}`
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		c := newClient(s.URL, "synthetic")
		_, e := c.stack(context.Background(), "prj_0123456789ABCDEF")
		s.Close()
		if e == nil {
			t.Error("malformed bounds accepted")
		}
	}
}

func TestStackReturnsLosslessGraph(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v0/projects/prj_0123456789ABCDEF/stack" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("wrong Stack export request")
		}
		io.WriteString(w, `{"version":1,"models":[],"agents":[],"apps":[],"tools":[{"slug":"lookup","spec":{"name":"Lookup","contracts":[{"name":"v1","type":"client","input_schema":{},"output_schema":{"const":9007199254740993,"examples":["1e400"]}}]}}]}`)
	}))
	defer s.Close()
	g, e := newClient(s.URL, "synthetic").stack(context.Background(), "prj_0123456789ABCDEF")
	if e != nil || g.Models == nil || g.Agents == nil || len(g.Tools) != 1 {
		t.Fatal("invalid typed export", e)
	}
	schema := obj(objects(obj(g.Tools[0]["spec"])["contracts"])[0]["output_schema"])
	if schema["const"] != json.Number("9007199254740993") || list(schema["examples"])[0] != "1e400" {
		t.Fatal("Stack export changed schema literals")
	}
}

func TestAppTransportCompleteGraphAndSafeProjection(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
		valid                    bool
	}{
		{"missing new graph", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[]}`, false},
		{"explicit empty", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[]}`, true},
		{"app", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","archived":true,"spec":{"name":"Product","models":{},"agents":{"main":{"agent":{"id":"agt_0123456789ABCDEF","slug":"main","future_secret":"never-output"}}},"users":["never-output"]},"runtime_key":"never-output"}]}`, true},
		{"missing connections", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","spec":{"name":"Product","models":{}}}]}`, false},
		{"invalid connections", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","spec":{"name":"Product","models":{},"agents":{"main":null}}}]}`, false},
		{"previous connection array", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","spec":{"name":"Product","models":{},"agents":[{"slug":"main"}]}}]}`, false},
		{"duplicate resources", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","spec":{"name":"Product","models":{},"agents":{}}},{"slug":"product","spec":{"name":"Other","models":{},"agents":{}}}]}`, false},
		{"unknown description", "GET", "/stack", `{"version":1,"models":[],"tools":[],"agents":[],"apps":[{"slug":"product","spec":{"name":"Product","models":{},"agents":{},"description":{"private":"never-output"}}}]}`, true},
		{"binding", "GET", "/stack/bindings", `{"version":1,"bindings":[{"kind":"app","slug":"product","id":"app_0123456789ABCDEF","future_secret":"never-output"}]}`, true},
		{"locator binding keeps opaque managed ID", "GET", "/stack/bindings", `{"version":1,"bindings":[{"kind":"app","slug":"product","id":"opaque"}]}`, true},
		{"plan", "POST", "/stack/plan", `{"version":1,"read_set":` + validReadSetJSON + `,"changes":[{"kind":"app","slug":"product","operation":"UPDATE","before":{"agents":{}},"after":{"agents":{"main":{"agent":{"slug":"main","future_secret":"never-output"}}}}}]}`, true},
		{"apply", "POST", "/stack/apply", `{"version":1,"changed":true,"resources":[{"kind":"app","id":"app_0123456789ABCDEF","etag":"opaque","version":1,"revision":1,"operation":"CREATE","changed":true,"future_secret":"never-output"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.body) }))
			defer s.Close()
			c := newClient(s.URL, "synthetic")
			defer c.http.CloseIdleConnections()
			var v any
			var err error
			if tc.path == "/stack" {
				v, err = c.stack(context.Background(), "prj_0123456789ABCDEF")
			} else {
				v, err = c.request(context.Background(), tc.method, "/v0/projects/prj_0123456789ABCDEF"+tc.path, "{}", "")
			}
			if (err == nil) != tc.valid || strings.Contains(wire(v), "never-output") {
				t.Fatal("incorrect App projection", err, wire(v))
			}
		})
	}
}

func TestAppPlanErasureScopeProjection(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		scope := `["users","conversations","files","configuration"]`
		if invalid {
			scope = `[{"private":"never-output"}]`
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"version":1,"read_set":`+validReadSetJSON+`,"changes":[{"kind":"app","slug":"product","operation":"DELETE","runtime_cascade":true,"erasure_scope":`+scope+`}]}`)
		}))
		c := newClient(s.URL, "synthetic")
		plan, err := c.request(context.Background(), "POST", "/v0/projects/prj_0123456789ABCDEF/stack/plan", "{}", "")
		c.http.CloseIdleConnections()
		s.Close()
		if invalid {
			if err == nil || strings.Contains(err.Error(), "never-output") {
				t.Fatal("unsafe scope response accepted", err)
			}
		} else if err != nil || wire(obj(list(plan["changes"])[0])["erasure_scope"]) != scope {
			t.Fatal("App deletion scope lost", err, wire(plan))
		}
	}
}

func TestAppReadSetIdentityAndCoverage(t *testing.T) {
	v, _ := decodeJSON([]byte(validReadSetJSON), false)
	m := obj(v)
	m["resources"] = append(list(m["resources"]), object{"kind": "app", "id": "app_0123456789ABCDEF", "etag": "opaque", "future_secret": "never-output"})
	m["bindings"] = append(list(m["bindings"]), object{"kind": "app", "slug": "product", "id": "app_0123456789ABCDEF"})
	out, err := projectReadSet(m)
	if err != nil || strings.Contains(wire(out), "never-output") {
		t.Fatal("valid App read-set rejected", err)
	}
	binding := obj(list(m["bindings"])[1])
	binding["id"] = "opaque"
	if _, err := projectReadSet(m); err == nil {
		t.Fatal("accepted an opaque App binding ID in the read set")
	}
	binding["id"] = "app_0123456789ABCDEF"
	obj(list(m["resources"])[1])["id"] = "agt_0123456789ABCDEF"
	if _, err := projectReadSet(m); err == nil {
		t.Fatal("invalid App ID accepted")
	}
	obj(list(m["resources"])[1])["id"] = "app_0123456789ABCDEF"
	m["credentials"] = append(list(m["credentials"]), object{"kind": "app", "id": "app_0123456789ABCDEF", "slug": "product", "target": "runtime", "version": 1})
	if _, err := projectReadSet(m); err == nil {
		t.Fatal("runtime key included in Stack read-set")
	}
}

func TestDiscoveryPaginationStopsAtNull(t *testing.T) {
	const path = "/v0/organizations"
	const opaque = "opaque +/?&="
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			if r.URL.Path != path || r.URL.RawQuery != "" {
				t.Errorf("unexpected first request %s", r.URL)
			}
			io.WriteString(w, `{"items":[{"id":"org_0123456789ABCDEF","slug":"first","name":"First"}],"next_cursor":"`+opaque+`"}`)
		case 2:
			if r.URL.Path != path || r.URL.Query().Get("cursor") != opaque {
				t.Errorf("continuation changed: %s", r.URL)
			}
			io.WriteString(w, `{"items":[{"id":"org_1123456789ABCDEF","slug":"last","name":"Last"}],"next_cursor":null}`)
		default:
			t.Error("unexpected request after terminal page")
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	items, err := newClient(s.URL, "synthetic").pages(context.Background(), path)
	if err != nil || len(items) != 2 || requests.Load() != 2 {
		t.Fatal(items, requests.Load(), err)
	}
}

func TestStorageBindingReaders(t *testing.T) {
	const binding = `{"kind":"storage","slug":"docs","id":"sto_0123456789ABCDEF"}`
	for _, tc := range []struct {
		method, endpoint, response, field string
	}{
		{"GET", "/stack/bindings", `{"version":1,"bindings":[` + binding + `]}`, ""},
		{"POST", "/stack/plan", `{"version":1,"read_set":` + strings.Replace(validReadSetJSON, `"bindings":[`, `"bindings":[`+binding+`,`, 1) + `,"changes":[]}`, "read_set"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			for _, id := range []string{"sto_0123456789ABCDEF", "mdl_0123456789ABCDEF"} {
				body := strings.Replace(tc.response, "sto_0123456789ABCDEF", id, 1)
				body = strings.Replace(body, `"kind":"storage"`, `"kind":"storage","future_secret":"never-output"`, 1)
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
				c := newClient(s.URL, "synthetic")
				out, err := c.request(context.Background(), tc.method, "/v0/projects/prj_0123456789ABCDEF"+tc.endpoint, "", "")
				c.http.CloseIdleConnections()
				s.Close()
				if strings.HasPrefix(id, "mdl_") {
					if err == nil {
						t.Fatal("accepted a Model ID as a Storage binding")
					}
					continue
				}
				if tc.field != "" {
					out = obj(out[tc.field])
				}
				items := list(out["bindings"])
				if err != nil || len(items) == 0 || wire(items[0]) != `{"id":"sto_0123456789ABCDEF","kind":"storage","slug":"docs"}` {
					t.Fatal("reviewed Storage binding not preserved", err, wire(out))
				}
			}
		})
	}
	t.Run("not managed", func(t *testing.T) {
		for _, field := range []string{"resources", "credentials"} {
			v, err := decodeJSON([]byte(validReadSetJSON), false)
			if err != nil {
				t.Fatal(err)
			}
			m := obj(v)
			entry := obj(list(m[field])[0])
			entry["kind"], entry["id"] = "storage", "sto_0123456789ABCDEF"
			if _, err := projectReadSet(m); err == nil {
				t.Fatalf("accepted managed Storage condition under %s", field)
			}
		}
	})
}

func TestConnectionStatusRequiresCredentialMode(t *testing.T) {
	c := object{"id": "nod_0123456789ABCDEF", "slug": "primary", "name": "Main", "provider": "openai", "model": "example", "configured": true, "revoked": false, "version": 1, "previous_runs": 0, "future": true}
	response := object{"connections": []any{c}}
	if _, err := connectionSnapshot(response, `"tag"`); err == nil {
		t.Fatal("missing credential mode accepted")
	}
	c["credential_mode"] = "api_key"
	if _, err := connectionSnapshot(response, `"tag"`); err != nil {
		t.Fatal(err)
	}
}
