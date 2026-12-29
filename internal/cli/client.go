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
	Take, Keep                                   []string
	AllowDelete, IncludeLocal                    bool
	AllowAccessRemoval                           bool
	WatchState                                   string
	AllowKeyDestinationChange                    bool
	ForwardTo, EventsTo                          string
	NoWatch                                      bool
	NoPager, APIFlag, ProjectFlag, AppFlag       bool
	ProjectName, ProjectSlug                     string
	Command                                      string
	Help                                         string
	Args                                         []string
	Root, API, Project, Organization, Output     string
	NonInteractive, Prune, Yes, NoColor, Verbose bool
	Recover, RequireEmpty                        bool
	ExplicitDir                                  string
	Layer                                        string
	Check, Remote                                bool
	AppCreate, Development                       bool
	AppPicker                                    bool
	App                                          string
	SecretFile, CredentialName, WebhookName      string
	Channel                                      string
	Connection, FromEnv                          string
	TestKey, QuotasWrite                         bool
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
	create := o.Command == "project" && len(o.Args) > 0 && o.Args[0] == "create"
	if create && explicit["project"] {
		return o, errors.New("Use --org, --name and --slug to create a Project, not --project")
	}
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
		if explicit["project"] || explicit["api-url"] || o.App != "" || o.Yes {
			return o, errors.New("offline commands do not accept a remote target or approval")
		}
		return o, nil
	}
	if o.Recover || o.Command == "unlink" {
		return o, nil // Offline recovery needs common local options, not a remote target.
	}
	o.APIFlag, o.ProjectFlag = explicit["api-url"], explicit["project"]
	if o.Command == "dev" && (o.ForwardTo != "" && !localReceiver(o.ForwardTo) || o.EventsTo != "" && !localReceiver(o.EventsTo)) {
		return o, errors.New("dev receivers require HTTP or HTTPS on loopback with an explicit port")
	}
	if o.environmentCredentials() || o.Command == "model" || o.Command == "env" || o.Command == "link" || o.Command == "status" || o.Command == "dev" || o.stackCommand() || o.appInfo() || o.Remote {
		o.AppFlag = o.App != ""
		if app, ok := env["AIMOUNT_APP"]; ok && o.App == "" && o.Project == "" {
			if !appAddress(app) {
				return o, errors.New("invalid AIMOUNT_APP")
			}
			o.App = app
		}
		o.AppPicker = o.Command == "link" && !o.NonInteractive && o.Project == "" && (o.App == "" || nameRE.MatchString(o.App))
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
	if v, ok := env["AIMOUNT_PROJECT"]; ok && usesBinding(o) && !explicit["project"] {
		if strings.TrimSpace(v) == "" {
			return o, errors.New("AIMOUNT_PROJECT is empty")
		}
		o.Project = v
	}
	if o.Project != "" && !validProjectSelector(o.Project) && !(o.Command == "link" && len(o.Args) == 1 && !o.NonInteractive && nameRE.MatchString(o.Project)) {
		return o, errors.New("specify org/project or id:prj_…; short slugs are only for interactive link")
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
	case "graph", "read_set":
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
		case "graph", "read_set", "version", "models", "tools", "agents", "apps", "slug", "archived", "spec",
			"name", "description", "instruction", "enabled", "current_contract", "contracts", "type", "input_schema", "output_schema", "webhook", "invocation_name", "timeout_seconds", "contract",
			"connections", "display_name", "provider", "api", "model", "base_url", "route_weight", "thinking", "output_token_parameter", "limits", "context_window_tokens", "max_output_tokens", "capabilities", "input_modalities", "output_modalities",
			"default_model", "default_plan", "plans", "tool_endpoint", "url", "url_source", "max_steps", "max_concurrent_runs",
			"min_output_tokens", "effort", "default", "allowed", "cost", "pricing", "multiplier", "input", "output", "cached_input", "cache_write", "reasoning", "quotas", "metric", "period", "enforcement", "visible",
			"credential_changes", "credentials", "mode", "target", "action", "value",
			"resources", "bindings", "kind", "id", "etag", "membership_incarnation", "membership_version", "membership_access_epoch", "project_lifecycle_epoch", "storage_dependency_digest":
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
			"missing_quota_cost", "invalid_effort",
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
	case "tool_secret_limit":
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
	connection := strings.Contains(path, "/models/") && strings.Contains(path, "/connections/")
	replace := connection && method == "POST" && strings.HasSuffix(path, "/replace-key")
	credential := credentialCollection(path)
	receiver := strings.HasPrefix(path, managementBase+"apps/") && strings.Contains(path, "/receiver/")
	resolving := method == "GET" && strings.HasPrefix(path, "/v0/resolve?")
	creatingProject := method == "POST" && strings.HasPrefix(path, "/v0/organizations/") && strings.HasSuffix(path, "/projects")
	creatingApp := method == "POST" && strings.HasPrefix(path, managementBase+"organizations/") && strings.HasSuffix(path, "/apps")
	creatingEnvironment := method == "POST" && strings.HasPrefix(path, managementBase+"apps/") && strings.HasSuffix(path, "/environments")
	mutation := creatingEnvironment || creatingApp || creatingProject || method == "POST" && (strings.HasSuffix(path, "/stack/apply") || strings.HasSuffix(path, "/merge/apply"))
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
	h := c.http
	if tag != "" {
		r.Header.Set("If-Match", tag)
	}
	if (credential != "" || connection) && method == "POST" {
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
	var v any = object{}
	if s != 204 {
		raw, err := io.ReadAll(io.LimitReader(response.Body, (16<<20)+1))
		if err != nil || len(raw) > 16<<20 {
			return bad(s, "invalid_response")
		}
		// Reject ambiguous credential identities, names and conflict details.
		strict := strings.HasPrefix(path, "/v1/management/") || resolving || creatingProject || connection || credential != "" || method == http.MethodGet && path == "/v0/auth/identity" && s == http.StatusUnauthorized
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
		if !creatingProject && (planning || mutation) && s == http.StatusBadRequest && code == "validation_failed" {
			apiErr.Fields = stackErrorFields(problem)
		}
		return nil, apiErr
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
	if resolving && s != http.StatusOK {
		return bad(s, "invalid_response")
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
	if creatingProject {
		if s != http.StatusCreated || validateDiscoveryResource(m, "prj") != nil || m["status"] != "active" || path != "/v0/organizations/"+str(m["organization_id"])+"/projects" {
			return bad(s, "invalid_response")
		}
		return fields(m, "id", "organization_id", "slug", "name", "status"), nil
	}
	if (mutation || planning) && strings.HasPrefix(path, managementBase+"apps/") {
		if s != 200 {
			return bad(s, "invalid_response")
		}
		return m, nil
	}
	if mutation {
		rs, ok := m["resources"].([]any)
		_, changed := m["changed"].(bool)
		if !numberIs(m["version"], 1) || !ok || !changed {
			return bad(s, "invalid_response")
		}
		out := []any{}
		for _, v := range rs {
			r := obj(v)
			if r == nil || !slices.Contains([]string{"model", "tool", "agent", "app"}, str(r["kind"])) {
				return bad(s, "invalid_response")
			}
			for _, k := range []string{"id", "etag", "operation"} {
				if _, ok := r[k].(string); !ok {
					return bad(s, "invalid_response")
				}
			}
			for _, k := range []string{"version", "revision"} {
				if _, ok := exactInt(r[k], maxSafe, -maxSafe); !ok {
					return bad(s, "invalid_response")
				}
			}
			if _, ok := r["changed"].(bool); !ok {
				return bad(s, "invalid_response")
			}
			out = append(out, fields(r, "kind", "id", "etag", "version", "revision", "operation", "changed"))
		}
		return object{"version": 1, "changed": m["changed"], "resources": out}, nil
	}
	if method == "GET" && path == "/v0/auth/identity" {
		p, a := obj(m["principal"]), obj(m["authentication"])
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
		for _, field := range []string{appCredentialsScope, "model_credentials", "project_create", "app_create"} {
			if v, present := a[field]; present && v != true {
				return bad(s, "invalid_response")
			}
		}
		auth := fields(a, "method", "expires_at", "pat_id", appCredentialsScope, "model_credentials", "project_create", "app_create")
		if v, ok := a["management"]; ok {
			g := managementPermissions(v)
			if g == nil {
				return bad(s, "invalid_response")
			}
			auth["management"] = g
		}
		return object{"principal": fields(p, "type", "user_id", "display_name"), "authentication": auth}, nil
	}
	if method == "GET" && strings.HasSuffix(path, "/stack/bindings") {
		bindings := projectBindings(m["bindings"], false)
		if !numberIs(m["version"], 1) || bindings == nil {
			return bad(s, "invalid_response")
		}
		return object{"version": 1, "bindings": bindings}, nil
	}
	if planning {
		changes, ok := m["changes"].([]any)
		if !numberIs(m["version"], 1) || obj(m["read_set"]) == nil || !ok {
			return bad(s, "invalid_response")
		}
		readSet, e := projectReadSet(obj(m["read_set"]))
		if e != nil {
			return bad(s, "invalid_response")
		}
		out := []any{}
		for _, v := range changes {
			r := obj(v)
			if r == nil || !slices.Contains([]string{"model", "tool", "agent", "app"}, str(r["kind"])) || !nameRE.MatchString(str(r["slug"])) || str(r["operation"]) == "" {
				return bad(s, "invalid_response")
			}
			projected := fields(r, "kind", "slug", "id", "operation", "archived", "runtime_cascade")
			if slices.Contains([]string{"DELETE", "ARCHIVE", "RESTORE"}, str(r["operation"])) {
				if name, ok := r["display_name"].(string); ok {
					projected["display_name"] = name
				}
				if r["kind"] == "tool" && contractRE.MatchString(str(r["current_contract"])) && (r["contract_type"] == "client" || r["contract_type"] == "server_webhook") {
					projected["contract_type"], projected["current_contract"] = r["contract_type"], r["current_contract"]
				}
			}
			if v, present := r["env_endpoint_changed"]; present {
				changed, ok := v.(bool)
				if !ok || (changed && (r["kind"] != "app" || (r["operation"] != "UPDATE" && r["operation"] != "CREATE"))) {
					return bad(s, "invalid_response")
				}
				projected["env_endpoint_changed"] = changed
			}
			if v, ok := r["erasure_scope"]; ok {
				scope, ok := v.([]any)
				if !ok {
					return bad(s, "invalid_response")
				}
				for _, item := range scope {
					if !slices.Contains([]string{"users", "conversations", "files", "configuration", "private_tests", "private_files"}, str(item)) {
						return bad(s, "invalid_response")
					}
				}
				projected["erasure_scope"] = scope
			}
			for _, sides := range [][2]string{{"before", "after"}, {"after", "before"}} {
				field, peer := sides[0], sides[1]
				if spec, ok := r[field]; ok {
					redactLiteralEndpoint := r["operation"] == "UPDATE" && obj(obj(r[peer])["tool_endpoint"])["url_source"] == "env"
					p := readRemoteSpec(str(r["kind"]), obj(spec), true, redactLiteralEndpoint)
					if p == nil {
						return bad(s, "invalid_response")
					}
					projected[field] = p
				}
			}
			if reviews, ok := r["credential_review"]; ok {
				a, ok := reviews.([]any)
				if !ok {
					return bad(s, "invalid_response")
				}
				safe := []any{}
				for _, v := range a {
					review := obj(v)
					if str(review["target"]) == "" || !slices.Contains([]string{"replace", "remove", "retain"}, str(review["action"])) {
						return bad(s, "invalid_response")
					}
					if _, ok := exactInt(review["expected_version"], maxSafe, 0); !ok {
						return bad(s, "invalid_response")
					}
					safe = append(safe, fields(review, "target", "action", "expected_version"))
				}
				projected["credential_review"] = safe
			}
			out = append(out, projected)
		}
		plan := object{"version": 1, "read_set": readSet, "changes": out}
		if raw, present := m["quota_resets"]; present {
			items, ok := raw.([]any)
			if !ok {
				return bad(s, "invalid_response")
			}
			resets := make([]any, 0, len(items))
			for _, v := range items {
				r := obj(v)
				if !nameRE.MatchString(str(r["app"])) || !nameRE.MatchString(str(r["key"])) || strings.TrimSpace(str(r["reason"])) == "" {
					return bad(s, "invalid_response")
				}
				for _, k := range []string{"before", "after"} {
					if val, ok := r[k]; ok && str(val) == "" {
						return bad(s, "invalid_response")
					}
				}
				resets = append(resets, fields(r, "app", "key", "reason", "before", "after"))
			}
			plan["quota_resets"] = resets
		}
		if raw, present := m["missing_tool_endpoints"]; present {
			items, ok := raw.([]any)
			if !ok || len(items) > 100000 {
				return bad(s, "invalid_response")
			}
			for _, item := range items {
				if !nameRE.MatchString(str(item)) {
					return bad(s, "invalid_response")
				}
			}
			plan["missing_tool_endpoints"] = items
		}
		return plan, nil
	}
	if method == "GET" && regexp.MustCompile(`^/v0/projects/prj_[0-9A-HJKMNP-TV-Z]{16}$`).MatchString(path) {
		if !idValid(str(m["id"]), "prj") || str(m["id"]) != strings.TrimPrefix(path, "/v0/projects/") || str(m["status"]) == "" {
			return bad(s, "invalid_response")
		}
		return discoveryProject(m)
	}
	base, _, _ := strings.Cut(path, "?")
	organizations := base == managementBase+"organizations" || base == "/v0/organizations"
	if method == "GET" && (base == "/v0/projects" || organizations || strings.HasPrefix(base, "/v0/organizations/")) {
		if !organizations && !strings.HasSuffix(base, "/projects") {
			if validateDiscoveryResource(m, "org") != nil || m["id"] != strings.TrimPrefix(base, "/v0/organizations/") {
				return bad(s, "invalid_response")
			}
			return fields(m, "id", "slug", "name", "created_at", "updated_at", "version", "role"), nil
		}
		items, ok := m["items"].([]any)
		if _, valid := pageCursor(m); !ok || !valid {
			return bad(s, "invalid_response")
		}
		out := make([]any, 0, len(items))
		for _, v := range items {
			item := obj(v)
			if organizations {
				if validateDiscoveryResource(item, "org") != nil {
					return bad(s, "invalid_response")
				}
				out = append(out, fields(item, "id", "slug", "name", "created_at", "updated_at", "version", "role"))
				continue
			}
			project, err := discoveryProject(item)
			if err != nil || project["status"] != "active" || base != "/v0/projects" && base != "/v0/organizations/"+str(project["organization_id"])+"/projects" {
				return bad(s, "invalid_response")
			}
			out = append(out, project)
		}
		return object{"items": out, "next_cursor": m["next_cursor"]}, nil
	}
	return m, nil
}

// stack owns the export boundary: fetch once, validate consumed fields and
// discard operational additions before returning the graph to its consumers.
func (c *Client) stack(ctx context.Context, projectID string) (graph, error) {
	g := emptyGraph()
	m, e := c.request(ctx, "GET", "/v0/projects/"+projectID+"/stack", "", "")
	if e != nil {
		return g, e
	}
	if !numberIs(m["version"], 1) {
		return g, &APIError{Status: 200, Code: "invalid_response"}
	}
	for _, kind := range []string{"model", "tool", "agent", "app"} {
		a, ok := m[kind+"s"].([]any)
		if !ok {
			return g, &APIError{Status: 200, Code: "invalid_response"}
		}
		out := []object{}
		seen := map[string]bool{}
		for _, v := range a {
			r := obj(v)
			if r == nil || !nameRE.MatchString(str(r["slug"])) || obj(r["spec"]) == nil {
				return g, &APIError{Status: 200, Code: "invalid_response"}
			}
			if kind == "app" && seen[str(r["slug"])] {
				return g, &APIError{Status: 200, Code: "invalid_response"}
			}
			seen[str(r["slug"])] = true
			if v, ok := r["archived"]; ok {
				if _, ok := v.(bool); !ok {
					return g, &APIError{Status: 200, Code: "invalid_response"}
				}
			}
			spec := readRemoteSpec(kind, obj(r["spec"]), false, false)
			if spec == nil {
				return g, &APIError{Status: 200, Code: "invalid_response"}
			}
			p := fields(r, "slug", "archived")
			p["spec"] = spec
			out = append(out, p)
		}
		switch kind {
		case "model":
			g.Models = out
		case "tool":
			g.Tools = out
		case "agent":
			g.Agents = out
		case "app":
			g.Apps = out
		}
	}
	return g, nil
}

// Validate App identities and uniqueness for discovery without tightening pull's legacy locator reads.
func (c *Client) discoveryBindings(ctx context.Context, path string) ([]object, error) {
	m, err := c.request(ctx, "GET", path, "", "")
	if err != nil {
		return nil, err
	}
	bindings := objects(m["bindings"])
	seen := make(map[[2]string]bool, len(bindings))
	for _, b := range bindings {
		kind, slug := str(b["kind"]), str(b["slug"])
		key := [2]string{kind, slug}
		if seen[key] || kind == "app" && !idValid(str(b["id"]), "app") {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		seen[key] = true
	}
	return bindings, nil
}

var stackResourcePrefixes = map[string]string{"model": "mdl", "tool": "tol", "agent": "agt", "app": "app"}

func projectBindings(value any, readSet bool) []any {
	bindings, ok := value.([]any)
	if !ok || (readSet && len(bindings) > 100000) {
		return nil
	}
	out := []any{}
	for _, v := range bindings {
		b := obj(v)
		kind, id := str(b["kind"]), str(b["id"])
		prefix := stackResourcePrefixes[kind]
		if kind == "storage" {
			prefix = "sto"
		}
		// The locator lookup historically accepts opaque IDs for managed kinds.
		if prefix == "" || id == "" || !nameRE.MatchString(str(b["slug"])) ||
			((readSet || kind == "storage") && !idValid(id, prefix)) {
			return nil
		}
		out = append(out, fields(b, "kind", "slug", "id"))
	}
	return out
}

var storageDependencyDigestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func projectReadSet(m object) (object, error) {
	bad := func() (object, error) { return nil, errors.New("invalid read-set response") }
	if m == nil {
		return bad()
	}
	out := object{}
	incarnation, ok := m["membership_incarnation"].(string)
	if !ok || incarnation == "" || len(incarnation) > 1024 {
		return bad()
	}
	out["membership_incarnation"] = incarnation
	if digest := str(m["storage_dependency_digest"]); !storageDependencyDigestRE.MatchString(digest) {
		return bad()
	} else {
		out["storage_dependency_digest"] = digest
	}
	for _, field := range []string{"membership_version", "membership_access_epoch", "project_lifecycle_epoch"} {
		minimum := int64(0)
		if field == "membership_version" {
			minimum = 1
		}
		if _, ok := exactInt(m[field], math.MaxInt64, minimum); !ok {
			return bad()
		}
		out[field] = m[field]
	}
	bindings := projectBindings(m["bindings"], true)
	if bindings == nil {
		return bad()
	}
	out["bindings"] = bindings
	for _, field := range []string{"resources", "credentials"} {
		a, ok := m[field].([]any)
		if !ok || len(a) > 100000 {
			return bad()
		}
		safe := []any{}
		for _, v := range a {
			r := obj(v)
			if r == nil {
				return bad()
			}
			kind := str(r["kind"])
			prefix, ok := stackResourcePrefixes[kind]
			if !ok {
				return bad()
			}
			id, ok := r["id"].(string)
			if !ok || (!idValid(id, prefix) && !(field == "credentials" && id == "")) {
				return bad()
			}
			switch field {
			case "resources":
				etag, ok := r["etag"].(string)
				if !ok || etag == "" || len(etag) > 1024 {
					return bad()
				}
				safe = append(safe, fields(r, "kind", "id", "etag"))
			case "credentials":
				if kind != "model" || !nameRE.MatchString(str(r["slug"])) || !nameRE.MatchString(str(r["target"])) {
					return bad()
				}
				if _, ok := exactInt(r["version"], math.MaxInt64, 0); !ok {
					return bad()
				}
				if digest, present := r["destination_digest"]; present && !storageDependencyDigestRE.MatchString(str(digest)) {
					return bad()
				}
				safe = append(safe, fields(r, "kind", "id", "slug", "target", "version", "destination_digest"))
			}
		}
		out[field] = safe
	}
	return out, nil
}
func discoveryProject(m object) (object, error) {
	owner := fields(obj(m["organization"]), "id", "slug", "name")
	if validateDiscoveryResource(m, "prj") != nil || validateDiscoveryResource(owner, "org") != nil || owner["id"] != m["organization_id"] {
		return nil, &APIError{Status: 200, Code: "invalid_response"}
	}
	project := fields(m, "id", "organization_id", "slug", "name", "created_at", "updated_at", "version", "status", "deleted_at", "restore_until")
	project["organization"] = owner
	return project, nil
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
