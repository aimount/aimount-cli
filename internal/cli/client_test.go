package cli

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type stackFixtureTransport func(*http.Request) (*http.Response, error)

func (f stackFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStackFailuresKeepStatusAndSafeDiagnostics(t *testing.T) {
	const path = "/v1/management/apps/app_0123456789ABCDEF/environments/env_0123456789ABCDEF/stack/"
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
	_, e := c.request(context.Background(), "POST", "/v1/management/apps/app_0123456789ABCDEF/environments/env_0123456789ABCDEF/stack/apply", "{}", "s1.original")
	if e == nil || writes.Load() != 1 {
		t.Fatalf("apply replayed automatically: writes=%d error=%v", writes.Load(), e)
	}
}

func TestWebhookLimitExplainsRotation(t *testing.T) {
	err := &APIError{Status: 409, Code: safeCredentialError(409, "webhook_secret_limit")}
	if !strings.Contains(err.Error(), "revoking") {
		t.Fatal(err)
	}
}

func TestInteractiveRevokeFailsClosed(t *testing.T) {
	const runtimePath = "/v1/management/apps/app_0000000000000001/environments/env_0000000000000001/keys"
	const app = "app_0000000000000001"
	const item = `{"id":"0000000000000001","name":"backend","app_id":"` + app + `","created_at":"2026-11-01T00:00:00Z"}`
	runtimePage := func(row string) string {
		return `{"environment_id":"env_0000000000000001","items":[` + row + `],"next_cursor":null}`
	}
	for _, tc := range []struct{ label, group, first, next, code string }{
		{"revoked-only", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"revoked_at":"2026-11-02T00:00:00Z"}`), "", "credential_not_found"},
		{"multiple-pages", apiKeys, strings.Replace(runtimePage(item), "null", `"next"`, 1), runtimePage(item), "invalid_response"},
		{"wrong-app", apiKeys, runtimePage(strings.Replace(item, app, "app_0000000000000002", 1)), "", "invalid_response"},
		{"malformed-expiry", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"expires_at":"unknown"}`), "", "invalid_response"},
		{"null-revocation", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"revoked_at":null}`), "", "invalid_response"},
		{"bad-later-page", apiKeys, strings.Replace(runtimePage(item), "null", `"next"`, 1), `{}`, "invalid_response"},
		{"duplicate-field", apiKeys, runtimePage(strings.TrimSuffix(item, "}") + `,"name":"different"}`), "", "invalid_response"},
		{"webhook-no-match", webhookSecrets, `{"items":[]}`, "", "credential_not_found"},
		{"webhook-ambiguous", webhookSecrets, `{"items":[` + item + `,` + item + `]}`, "", "invalid_response"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			path := runtimePath
			if tc.group == webhookSecrets {
				path = strings.Replace(runtimePath, "/keys", "/integration/tools/secrets", 1)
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
			_, err := r.manageAppCredentials(newClient(s.URL, "synthetic"), o, "env_0000000000000001", app)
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
	o, err := parseOptions([]string{"--dir", ".", "plan", "--api-url", "https://API.example:443/base/", "--app", "id:app_0000000000000001", "--json"}, map[string]string{"AIMOUNT_API_URL": ""}, true)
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

func TestTransportRefusesRedirectAndUnknownApply(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Location", "/secret")
		w.WriteHeader(307)
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	_, err := c.request(context.Background(), "POST", "/v1/management/apps/app_0000000000000001/environments/env_0000000000000001/stack/apply", "{}", "original")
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
		w.Write([]byte(`{"app_id":"app_0000000000000001","environment_id":"env_0000000000000001","changed":false,"endpoints_hidden":false,"changes":[],"retained":[],"future_secret":"never-output"}`))
	}))
	defer s.Close()
	c := newClient(s.URL, "synthetic")
	if _, err := c.serverTime(); err == nil {
		t.Fatal("missing Date accepted")
	}
	v, err := c.request(context.Background(), "POST", "/v1/management/apps/app_0000000000000001/environments/env_0000000000000001/stack/apply", "{}", "original")
	if err != nil {
		t.Fatal(err)
	}
	v, err = stackResponse(v, "app_0000000000000001", "env_0000000000000001", false)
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
		{"/v1/management/organizations", `{"items":[{"id":"org_0123456789ABCDEF","slug":"example_org","name":"Safe Organization","future_secret":"never-output"}],"next_cursor":null}`, `{"items":[{"id":"org_0123456789ABCDEF","name":"Safe Organization","slug":"example_org"}],"next_cursor":null}`},
		{"/v1/management/organizations", `{"items":[]}`, ""},
		{"/v1/management/organizations", `{"items":[],"next_cursor":""}`, ""},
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

func TestDiscoveryPaginationStopsAtNull(t *testing.T) {
	const path = "/v1/management/organizations"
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
