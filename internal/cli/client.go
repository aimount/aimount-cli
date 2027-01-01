package cli

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/idna"
)

const defaultAPI = "https://api.aimount.io"

type Options struct {
	CheckMode, CheckText, CheckSession, RecoverKey string
	CatalogMatch, CustomModel                      string
	SampleRates                                    bool
	TokenPolicy, TokenExpiry, Overlap              string
	DocumentPath, Folder, DownloadTo               string
	Overwrite, DryRun                              bool
	Take, Keep                                     []string
	AllowDelete, IncludeLocal                      bool
	AllowAccessRemoval                             bool
	WatchState                                     string
	AllowKeyDestinationChange                      bool
	ForwardTo, EventsTo                            string
	NoWatch                                        bool
	NoPager, APIFlag, AppFlag                      bool
	AppName, AppSlug                               string
	Command                                        string
	Help                                           string
	Args                                           []string
	Root, API, Organization, Output                string
	NonInteractive, Prune, Yes, NoColor, Verbose   bool
	Recover, RequireEmpty                          bool
	ExplicitDir                                    string
	Layer                                          string
	Check, Remote                                  bool
	AppCreate, Development                         bool
	AppPicker                                      bool
	App                                            string
	SecretFile, CredentialName, WebhookName        string
	Channel                                        string
	Connection, FromEnv                            string
	TestKey, QuotasWrite                           bool
}

func normalizeAPI(value string) (string, error) {
	bad := func() (string, error) { return "", errors.New("invalid API URL") }
	if strings.ContainsAny(value, "?#\\") || strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return bad()
	}
	// net/url decodes escaped non-ASCII host bytes, so inspect the authority first.
	_, authority, _ := strings.Cut(value, "://")
	authority, _, _ = strings.Cut(authority, "/")
	if strings.Contains(authority, "%") {
		return bad()
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || !slices.Contains([]string{"http", "https"}, u.Scheme) {
		return bad()
	}
	host := strings.ToLower(u.Hostname())
	ip, ipErr := netip.ParseAddr(host)
	if strings.HasPrefix(u.Host, "[") {
		if ipErr != nil || !ip.Is6() || ip.Zone() != "" {
			return bad()
		}
		host = ip.String()
		if ip.Is4In6() {
			b := ip.As16()
			host = "::ffff:" + strconv.FormatUint(uint64(b[12])<<8|uint64(b[13]), 16) + ":" + strconv.FormatUint(uint64(b[14])<<8|uint64(b[15]), 16)
		}
	} else {
		host, err = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.StrictDomainName(false), idna.BidiRule(), idna.CheckHyphens(false), idna.VerifyDNSLength(false)).ToASCII(host)
		if err != nil || host == "" || strings.ContainsAny(host, "%/:@[]\\?#<>^|") || strings.IndexFunc(host, unicode.IsControl) >= 0 {
			return bad()
		}
		host = strings.ToLower(host)
		if ip, e := netip.ParseAddr(host); e == nil {
			if !ip.Is4() {
				return bad()
			}
		} else {
			// Numeric final labels are ambiguous browser IPv4 spellings, not DNS.
			domain := strings.TrimSuffix(host, ".")
			last := domain[strings.LastIndexByte(domain, '.')+1:]
			hex := strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == ""
			if hex || last != "" && strings.Trim(last, "0123456789") == "" {
				return bad()
			}
		}
	}
	loopback := host == "::1"
	if ip, e := netip.ParseAddr(host); e == nil && ip.Is4() {
		loopback = ip.As4()[0] == 127
	}
	if u.Scheme == "http" && host != "localhost" && !loopback {
		return bad()
	}
	port := u.Port()
	if port != "" {
		number, e := strconv.ParseUint(port, 10, 16)
		if e != nil {
			return bad()
		}
		port = strconv.FormatUint(number, 10)
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	parts := strings.Split(u.EscapedPath(), "/")
	stack := []string{}
	for i, part := range parts {
		dot := strings.ToLower(strings.ReplaceAll(strings.ToLower(part), "%2e", "."))
		switch dot {
		case ".":
			if i == len(parts)-1 {
				stack = append(stack, "")
			}
		case "..":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			if i == len(parts)-1 {
				stack = append(stack, "")
			}
		default:
			stack = append(stack, part)
		}
	}
	escaped := strings.Join(stack, "/")
	decoded, e := url.PathUnescape(escaped)
	if e != nil {
		return bad()
	}
	u.Path, u.RawPath = decoded, escaped
	return strings.TrimRight(u.String(), "/"), nil
}

func resolveOptions(o Options, explicit map[string]bool, env map[string]string, tty bool) (Options, error) {
	if !slices.Contains([]string{"text", "json"}, o.Output) {
		return o, errors.New("invalid output format")
	}
	o.NonInteractive = o.NonInteractive || o.Output == "json" || env["CI"] == "true" || !tty
	if err := validateCredentialOptions(o); err != nil {
		return o, err
	}
	var err error
	o.Root, err = filepath.Abs(o.Root)
	if err != nil {
		return o, errors.New("invalid root")
	}
	create := o.Command == "app" && len(o.Args) > 0 && o.Args[0] == "create"
	if explicit["dir"] {
		o.ExplicitDir = o.Root
	} else if !create && o.Command != "auth" && o.Command != "org" {
		candidate := filepath.Join(o.Root, "aimount")
		if st, e := os.Lstat(candidate); e == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return o, errors.New("Refusing symlinked aimount directory; choose --dir explicitly")
			}
			if st.IsDir() {
				o.Root = candidate
			}
		} else if !os.IsNotExist(e) {
			return o, errors.New("Cannot inspect aimount directory")
		}
	}
	if o.Command == "render" || o.Command == "generate" && !o.Remote {
		if explicit["api-url"] || o.App != "" || o.Yes {
			return o, errors.New("offline commands do not accept a remote target or approval")
		}
		return o, nil
	}
	if o.Recover || o.Command == "unlink" {
		return o, nil // Offline recovery needs common local options, not a remote target.
	}
	o.APIFlag = explicit["api-url"]
	if o.Command == "dev" && (o.ForwardTo != "" && !localReceiver(o.ForwardTo) || o.EventsTo != "" && !localReceiver(o.EventsTo)) {
		return o, errors.New("dev receivers require HTTP or HTTPS on loopback with an explicit port")
	}
	if usesBinding(o) {
		o.AppFlag = o.App != ""
		if app, ok := env["AIMOUNT_APP"]; ok && o.App == "" {
			if !appAddress(app) {
				return o, errors.New("invalid AIMOUNT_APP")
			}
			o.App = app
		}
		o.AppPicker = o.Command == "link" && !o.NonInteractive && (o.App == "" || nameRE.MatchString(o.App))
		if o.App != "" && !appAddress(o.App) && !o.AppPicker || o.Layer != "" && !validSelector(o.Layer, "env") {
			return o, errors.New("provide org/app or id:app_… and a valid Environment selector")
		}
	}
	if o.APIFlag {
		o.API, err = normalizeAPI(o.API)
	} else if v, ok := env["AIMOUNT_API_URL"]; ok {
		if strings.TrimSpace(v) == "" {
			return o, errors.New("AIMOUNT_API_URL is empty")
		}
		o.API, err = normalizeAPI(v)
	}
	if err != nil {
		return o, err
	}
	if o.Organization != "" && !validSelector(o.Organization, "org") {
		return o, errors.New("expected an Organization slug or id:org_…")
	}
	return o, nil
}

type APIError struct {
	Status       int
	Code         string
	RetryAfter   float64
	Unknown      bool
	CredentialID string
	Fields       []validationField
}

type validationField struct {
	Path string `json:"path"`
	Code string `json:"code"`
}

var fieldIndex = regexp.MustCompile(`^(0|[1-9][0-9]{0,7})\]$`)

// Diagnostics name known wire fields, not arbitrary identifiers from the API.
func validStackFieldPath(path string) bool {
	if len(path) > 128 {
		return false
	}
	root, _, _ := strings.Cut(path, ".")
	switch root {
	case "body", "prune":
		return path == root
	case "graph", "read_set", "configuration":
	default:
		return false
	}
	for part := range strings.SplitSeq(path, ".") {
		name, index, indexed := strings.Cut(part, "[")
		if indexed {
			switch name {
			case "models", "tools", "agents", "apps", "connections", "contracts", "credential_changes", "input_modalities", "output_modalities", "resources", "bindings", "credentials", "allowed":
				if !fieldIndex.MatchString(index) {
					return false
				}
			default:
				return false
			}
		}
		switch name {
		case "configuration", "max_input_tokens", "default_output_tokens", "text", "file", "image", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		case "graph", "read_set", "version", "models", "tools", "agents", "apps", "slug", "archived", "spec",
			"name", "description", "instruction", "enabled", "current_contract", "contracts", "type", "input_schema", "output_schema", "webhook", "invocation_name", "timeout_seconds", "contract",
			"connections", "display_name", "provider", "api", "model", "base_url", "route_weight", "thinking", "output_token_parameter", "limits", "context_window_tokens", "max_output_tokens", "capabilities", "input_modalities", "output_modalities",
			"default_model", "compaction", "default_plan", "plans", "tool_endpoint", "url", "url_source", "max_steps", "max_concurrent_runs",
			"min_output_tokens", "effort", "default", "allowed", "cost", "pricing", "multiplier", "input", "output", "cached_input", "cache_write", "reasoning", "quotas", "metric", "period", "enforcement", "visible",
			"credential_changes", "credentials", "mode", "target", "action", "value",
			"resources", "bindings", "kind", "id", "etag", "membership_incarnation", "membership_version", "membership_access_epoch", "app_lifecycle_epoch", "storage_dependency_digest":
		default:
			return false
		}
	}
	return true
}

func stackErrorFields(body object) []validationField {
	var safe []validationField
	raw := list(obj(body["details"])["fields"])
	for _, v := range raw[:min(len(raw), 100)] {
		field := obj(v)
		path, code := str(field["path"]), str(field["code"])
		if validStackFieldPath(path) && slices.Contains([]string{
			"missing_quota_cost", "invalid_effort", "incompatible",
			"invalid", "required", "invalid_type", "unknown_field", "empty_graph", "duplicate_resource", "unknown_reference", "unavailable_reference", "root_keyword_not_allowed", "credential_revoked",
		}, code) {
			safe = append(safe, validationField{path, code})
		}
	}
	return safe
}

func (e *APIError) Error() string {
	if e.Unknown {
		return "apply outcome unknown; preserve the original request and key"
	}
	switch e.Code {
	case "credential_name_conflict":
		message := "Credential name already in use. Check the list before choosing another name."
		if e.CredentialID != "" {
			message += " Credential ID: " + e.CredentialID
		}
		return message
	case "webhook_secret_limit", "tool_secret_limit":
		return "Two webhook secrets are already active. Verify the switch before revoking one."
	case "invalid_credential", "unauthorized":
		return "The API did not accept your credentials."
	case "permission_denied":
		return "You don't have permission for this action. Check your role and token permissions."
	case "not_found":
		return "Resource not found or unavailable. Check the selected target."
	case "transport_unavailable":
		return "Cannot reach the API. Check the address, network and TLS configuration."
	case "invalid_response":
		return "Unexpected API response. Check the API address and CLI version."
	case "slug_reserved":
		return "This slug is reserved. Choose another slug."
	case "validation_failed":
		return "The API rejected the input. Check the supplied fields."
	case "payload_too_large":
		return "The request or plan is too large. Reduce its size and review again."
	case "stack_prune_required":
		return "The Stack would delete resources. Review the plan before allowing deletion with --prune."
	case "stack_read_set_conflict", "stack_credential_conflict", "precondition_failed":
		return "The saved state changed. Review the current configuration before retrying."
	case "provider_test_failed":
		return "Provider test failed. Check the Connection and provider credentials."
	case "app_archived":
		return "This App is archived. Restore it before managing credentials."
	}
	if e.Status == http.StatusTooManyRequests {
		return "Too many requests. Wait before trying again."
	}
	return "The API could not complete the request. Use --verbose for details."
}

type Client struct {
	API, token string
	http       *http.Client
	date       time.Time
	observed   time.Time
}

func boundedHTTP() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 35 * time.Second
	t.MaxResponseHeaderBytes = 64 << 10
	return &http.Client{Transport: t, Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func newClient(api, token string) *Client {
	return &Client{API: api, token: token, http: boundedHTTP()}
}
func (c *Client) serverTime() (int64, error) {
	if c.date.IsZero() {
		return 0, errors.New("server Date unavailable; apply was not sent")
	}
	return c.date.Add(time.Since(c.observed)).UnixMilli(), nil
}

const currentTokenPath = "/v1/management/tokens/current"

func (c *Client) request(ctx context.Context, method, path, body, key string) (object, error) {
	return c.requestWithTag(ctx, method, path, body, key, "")
}
func (c *Client) requestWithTag(ctx context.Context, method, path, body, key, tag string) (object, error) {
	return c.send(ctx, method, path, body, key, tag, false)
}
func (c *Client) send(ctx context.Context, method, path, body, key, tag string, recovery bool) (object, error) {
	parts := strings.SplitN(path, "/", 9)
	check := method == "POST" && len(parts) == 9 && parts[5] == "environments" && parts[7] == "check"
	connection := strings.HasSuffix(path, "/connection-test") || strings.Contains(path, "/models/") && strings.Contains(path, "/connections/")
	replace := connection && method == "POST" && strings.HasSuffix(path, "/replace-key")
	credential := credentialCollection(path)
	receiver := strings.HasPrefix(path, managementBase+"apps/") && strings.Contains(path, "/receiver/")
	creatingApp := method == "POST" && strings.HasPrefix(path, managementBase+"organizations/") && strings.HasSuffix(path, "/apps")
	creatingEnvironment := method == "POST" && strings.HasPrefix(path, managementBase+"apps/") && strings.HasSuffix(path, "/environments")
	storage := strings.Contains(path, "/storages/")
	storageWrite := storage && key != ""
	automationWrite := method != "GET" && strings.Contains(path, "/automation-tokens")
	mutation := automationWrite || storageWrite || creatingEnvironment || creatingApp || method == "POST" && (strings.HasSuffix(path, "/stack/apply") || strings.HasSuffix(path, "/merge/apply"))
	planning := method == "POST" && (strings.HasSuffix(path, "/stack/plan") || strings.HasSuffix(path, "/merge/plan"))
	bad := func(status int, code string) (object, error) {
		return nil, &APIError{Status: status, Code: code, Unknown: mutation || replace}
	}
	r, err := http.NewRequestWithContext(ctx, method, c.API+path, strings.NewReader(body))
	if err != nil {
		return bad(0, "transport_unavailable")
	}
	// net/http treats Idempotency-Key as permission to replay a POST when a
	// pooled connection dies. Recovery here is exclusively manual and exact.
	if mutation {
		r.GetBody = nil
	}
	r.Header.Set("Authorization", "Bearer "+c.token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if recovery {
		r.Header.Set("Idempotency-Recovery-Only", "true")
	}
	h := c.http
	if tag != "" {
		r.Header.Set("If-Match", tag)
	}
	if check || automationWrite || storageWrite || (credential != "" || connection) && method == "POST" {
		// Use a fresh HTTP/1 connection: neither connection reuse nor protocol retries can replay issuance.
		h = boundedHTTP()
		t := h.Transport.(*http.Transport)
		t.Protocols = new(http.Protocols)
		t.Protocols.SetHTTP1(true)
		t.DisableKeepAlives = true
		r.GetBody = nil
		defer h.CloseIdleConnections()
	}
	response, err := h.Do(r)
	if err != nil {
		return bad(0, "transport_unavailable")
	}
	defer response.Body.Close()
	if date, err := http.ParseTime(response.Header.Get("Date")); err == nil {
		c.date = date
		c.observed = time.Now()
	}
	s := response.StatusCode
	if s >= 300 && s < 400 {
		return bad(s, "redirect_refused")
	}
	if check && s == http.StatusAccepted && strings.HasSuffix(path, "/stop") {
		if n, err := io.Copy(io.Discard, io.LimitReader(response.Body, 1)); err != nil || n != 0 {
			return bad(s, "invalid_response")
		}
		return object{}, nil
	}
	var v any = object{}
	if s != 204 {
		raw, err := io.ReadAll(io.LimitReader(response.Body, (16<<20)+1))
		if err != nil || len(raw) > 16<<20 {
			return bad(s, "invalid_response")
		}
		// Reject ambiguous credential identities, names and conflict details.
		strict := strings.HasPrefix(path, "/v1/management/") || connection || credential != "" || method == http.MethodGet && path == "/v0/auth/identity" && s == http.StatusUnauthorized
		v, err = decodeJSON(raw, strict)
		if err != nil {
			return bad(s, "invalid_response")
		}
	}
	m := obj(v)
	if m == nil {
		return bad(s, "invalid_response")
	}
	if s < 200 || s >= 300 {
		problem := obj(m["error"])
		code := str(problem["code"])
		var credentialID string
		if receiver {
			switch code {
			case "permission_denied", "invalid_credential", "not_found", "validation_failed", "app_version_conflict", "service_unavailable", "rate_limited":
			default:
				code = "request_failed"
			}
		} else if connection {
			switch code {
			case "permission_denied", "invalid_credential", "not_found", "validation_failed", "precondition_failed", "model_credential_conflict", "provider_test_failed", "idempotency_conflict", "idempotency_in_progress", "idempotency_key_expired":
			default:
				code = "request_failed"
			}
		} else if credential != "" {
			code = safeCredentialError(s, code)
			if code == "credential_name_conflict" {
				if id := str(obj(problem["details"])["credential_id"]); credentialIDValid(id) {
					credentialID = id
				}
			}
		} else if !regexp.MustCompile(`^[a-z0-9_]{1,80}$`).MatchString(code) {
			code = "request_failed"
		}
		retry := 0.0
		h := response.Header.Get("Retry-After")
		if regexp.MustCompile(`^\d+$`).MatchString(h) {
			retry, _ = strconv.ParseFloat(h, 64)
		} else if tm, e := http.ParseTime(h); e == nil {
			retry = time.Until(tm).Seconds()
			if retry < 0 {
				retry = 0
			}
		}
		// A body timeout may occur before the server resolves an earlier attempt's receipt.
		unknown := (mutation || replace) && (s >= 500 || s == http.StatusRequestTimeout || code == "request_timeout" || code == "idempotency_in_progress")
		if replace && (s == http.StatusGone || code == "request_failed") {
			unknown = true
		}
		apiErr := &APIError{Status: s, Code: code, RetryAfter: retry, Unknown: unknown, CredentialID: credentialID}
		if (planning || mutation) && s == http.StatusBadRequest && code == "validation_failed" {
			apiErr.Fields = stackErrorFields(problem)
		}
		return nil, apiErr
	}
	if check {
		want := 202
		if strings.HasSuffix(path, "/start") {
			want = 200
		}
		if s != want {
			return bad(s, "invalid_response")
		}
		return m, nil
	}
	if automationWrite {
		want := 200
		if method == "DELETE" {
			want = 204
		} else if method == "POST" && strings.HasSuffix(path, "/automation-tokens") {
			want = 201
		}
		if s != want {
			return bad(s, "invalid_response")
		}
		return m, nil
	}
	if path == currentTokenPath && s != 204 {
		return bad(s, "invalid_response")
	}
	if receiver {
		switch {
		case strings.HasSuffix(path, "/poll"):
			if s != 204 && (s != 200 || len(m) == 0) {
				return bad(s, "invalid_response")
			}
		case strings.HasSuffix(path, "/finish"), strings.HasSuffix(path, "/close"):
			if s != 204 {
				return bad(s, "invalid_response")
			}
		default:
			if s != 200 {
				return bad(s, "invalid_response")
			}
		}
	}
	if method == "GET" && strings.HasPrefix(path, "/v1/management/") && s != 200 {
		return bad(s, "invalid_response")
	}
	if connection {
		if s != 200 {
			return bad(s, "invalid_response")
		}
		if method == "GET" {
			if len(response.Header.Values("ETag")) != 1 {
				return bad(s, "invalid_response")
			}
			return connectionSnapshot(m, response.Header.Get("ETag"))
		}
		if replace {
			if !idValid(str(m["model_id"]), "mdl") || m["credentials_changed"] != true || m["configuration_changed"] != false {
				return bad(s, "invalid_response")
			}
			return fields(m, "model_id"), nil
		}
		if m["ok"] != true {
			return bad(s, "invalid_response")
		}
		return object{"ok": true}, nil
	}
	if credential != "" {
		if credential == "keys" && method == "GET" && m["environment_id"] != strings.Split(path, "/")[6] {
			return bad(s, "invalid_response")
		}
		want := map[string]int{"GET": 200, "POST": 201, "DELETE": 204}[method]
		if s != want {
			return bad(s, "invalid_response")
		}
		if credential == "keys" && method == "GET" {
			if cursor, ok := pageCursor(m); !ok || len(cursor) > 2048 {
				return bad(s, "invalid_response")
			}
		}
	}
	if creatingEnvironment {
		if s != 201 || m["type"] != "personal" || !idValid(str(m["id"]), "env") || !nameRE.MatchString(str(m["slug"])) || path != managementBase+"apps/"+str(m["app_id"])+"/environments" {
			return bad(s, "invalid_response")
		}
		return fields(m, "id", "app_id", "slug", "type"), nil
	}
	if creatingApp {
		if s != 201 || !idValid(str(m["app_id"]), "app") || !idValid(str(m["production_id"]), "env") {
			return bad(s, "invalid_response")
		}
		return fields(m, "app_id", "production_id"), nil
	}
	if storage {
		if strings.HasSuffix(path, "/impact") && method == "GET" {
			if len(response.Header.Values("ETag")) != 1 || !strongETag.MatchString(response.Header.Get("ETag")) {
				return bad(s, "invalid_response")
			}
			m["etag"] = response.Header.Get("ETag")
		}
		want := 200
		if method == "DELETE" {
			want = 204
		} else if method == "POST" && (strings.HasSuffix(path, "/documents") || strings.HasSuffix(path, "/versions") && m["unchanged"] != true) {
			want = 201
		}
		if s != want {
			return bad(s, "invalid_response")
		}
		return m, nil
	}
	if (mutation || planning) && strings.HasPrefix(path, managementBase+"apps/") {
		if s != 200 {
			return bad(s, "invalid_response")
		}
		return m, nil
	}
	if method == "GET" && path == "/v0/auth/identity" {
		p, a := obj(m["principal"]), obj(m["authentication"])
		if a["method"] == "automation" || strings.HasPrefix(c.token, "aim_aut_") {
			id := str(p["token_id"])
			if a["method"] != "automation" || p["type"] != "automation" || !idValid(id, "aut") || !strings.HasPrefix(c.token, "aim_"+id+"_") || p["user_id"] != nil {
				return bad(s, "invalid_response")
			}
			for _, key := range []string{"app", "organization", "environment"} {
				prefix := key
				if key == "organization" {
					prefix = "org"
				} else if key == "environment" {
					prefix = "env"
				}
				if !idValid(str(p[key+"_id"]), prefix) || !nameRE.MatchString(str(p[key+"_slug"])) {
					return bad(s, "invalid_response")
				}
			}
			if _, ok := p["environment_required"].(bool); !ok || str(p["app_name"]) == "" || str(p["organization_name"]) == "" || str(p["environment_type"]) == "" {
				return bad(s, "invalid_response")
			}
			grants := managementPermissions(a["management"])
			if grants == nil {
				return bad(s, "invalid_response")
			}
			auth := object{"method": "automation", "management": grants}
			if expiry := str(a["expires_at"]); expiry != "" {
				if _, err := time.Parse(time.RFC3339, expiry); err != nil {
					return bad(s, "invalid_response")
				}
				auth["expires_at"] = expiry
			}
			return object{"principal": fields(p, "type", "token_id", "organization_id", "organization_slug", "organization_name", "app_id", "app_slug", "app_name", "environment_id", "environment_slug", "environment_type", "environment_required"), "authentication": auth}, nil
		}
		if !idValid(str(p["user_id"]), "usr") || a["method"] != "pat" {
			return bad(s, "invalid_response")
		}
		for _, k := range []string{"type", "display_name"} {
			if v, ok := p[k]; ok {
				if _, ok := v.(string); !ok {
					return bad(s, "invalid_response")
				}
			}
		}
		for _, k := range []string{"expires_at", "pat_id"} {
			if v, ok := a[k]; ok {
				if _, ok := v.(string); !ok {
					return bad(s, "invalid_response")
				}
			}
		}
		if v, present := a["app_create"]; present && v != true {
			return bad(s, "invalid_response")
		}
		auth := fields(a, "method", "expires_at", "pat_id", "app_create")
		if v, ok := a["management"]; ok {
			g := managementPermissions(v)
			if g == nil {
				return bad(s, "invalid_response")
			}
			auth["management"] = g
		}
		return object{"principal": fields(p, "type", "user_id", "display_name"), "authentication": auth}, nil
	}
	base, _, _ := strings.Cut(path, "?")
	if method == "GET" && base == managementBase+"organizations" {
		items, ok := m["items"].([]any)
		if _, valid := pageCursor(m); !ok || !valid {
			return bad(s, "invalid_response")
		}
		out := make([]any, 0, len(items))
		for _, v := range items {
			item := obj(v)
			if validateDiscoveryResource(item, "org") != nil {
				return bad(s, "invalid_response")
			}
			out = append(out, fields(item, "id", "slug", "name", "created_at", "updated_at", "version", "role"))
		}
		return object{"items": out, "next_cursor": m["next_cursor"]}, nil
	}
	return m, nil
}

func validateDiscoveryResource(m object, prefix string) error {
	if m == nil || !idValid(str(m["id"]), prefix) || !nameRE.MatchString(str(m["slug"])) || strings.TrimSpace(str(m["name"])) == "" {
		return errors.New("invalid_response")
	}
	for _, k := range []string{"organization_id", "created_at", "updated_at", "status", "deleted_at", "restore_until", "role"} {
		if v, ok := m[k]; ok && v != nil {
			if _, ok := v.(string); !ok {
				return errors.New("invalid_response")
			}
		}
	}
	if v, ok := m["version"]; ok {
		if _, ok := exactInt(v, math.MaxInt64, 1); !ok {
			return errors.New("invalid_response")
		}
	}
	if v, ok := m["organization_id"]; ok && !idValid(str(v), "org") {
		return errors.New("invalid_response")
	}
	return nil
}

// An empty result represents an explicit null; missing and invalid cursors fail.
func pageCursor(page object) (string, bool) {
	value, present := page["next_cursor"]
	if value == nil {
		return "", present
	}
	cursor, ok := value.(string)
	return cursor, ok && cursor != ""
}

func (c *Client) pages(ctx context.Context, path string) ([]any, error) {
	items := []any{}
	seen := map[string]bool{}
	for {
		p, err := c.request(ctx, "GET", path, "", "")
		if err != nil {
			return nil, err
		}
		a, ok := p["items"].([]any)
		if !ok {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		items = append(items, a...)
		if len(items) > 100000 {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		cursor, ok := pageCursor(p)
		if !ok || seen[cursor] {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		if cursor == "" {
			return items, nil
		}
		seen[cursor] = true
		path = strings.Split(path, "?")[0] + "?cursor=" + url.QueryEscape(cursor)
	}
}
