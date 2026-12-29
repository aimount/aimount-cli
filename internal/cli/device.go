package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
)

const cliScope = "development"

var developmentLevels = []string{"agents", "models", "tools", "storages", "documents", "access"}
var developmentFlags = []string{"provider_credentials", "app_credentials", "webhook_endpoint", "webhook_secrets", "agent_testing", "analytics", "diagnostics"}

func managementPermissions(raw any) object {
	m := obj(raw)
	if m == nil {
		return nil
	}
	validLevel := func(v any) bool { return v == "read" || v == "write" || v == "full" || v == "none" }
	if v, ok := m["app"]; ok && !validLevel(v) {
		return nil
	}
	if v, ok := m["usage"]; ok {
		if _, ok := v.(bool); !ok {
			return nil
		}
	}
	result := fields(m, "app", "usage")
	if value, ok := m["resources"]; ok {
		r := obj(value)
		if r == nil {
			return nil
		}
		resources := fields(r, developmentLevels...)
		for _, v := range resources {
			if !validLevel(v) {
				return nil
			}
		}
		for _, name := range append(developmentFlags, "user_data", "quota_adjustments", "automation_tokens") {
			if v, ok := r[name]; ok {
				if _, ok := v.(bool); !ok {
					return nil
				}
				resources[name] = v
			}
		}
		result["resources"] = resources
	}
	return result
}

var patPattern = regexp.MustCompile(`^aim_(pat_[0-9A-HJKMNP-TV-Z]{16})_[A-Za-z0-9_-]{43}$`)

func hasCLIGrants(identity object) bool {
	auth := obj(identity["authentication"])
	m := obj(auth["management"])
	r := obj(m["resources"])
	if auth["app_create"] != true || m["usage"] != true || m["app"] != "write" && m["app"] != "full" {
		return false
	}
	for _, k := range developmentLevels {
		if r[k] != "full" {
			return false
		}
	}
	for _, k := range developmentFlags {
		if r[k] != true {
			return false
		}
	}
	return true
}

func verificationURIs(v object) (string, string, error) {
	bad := func() (string, string, error) { return "", "", errors.New("invalid verification URLs") }
	a, e := url.Parse(str(v["verification_uri"]))
	if e != nil {
		return bad()
	}
	b, e := url.Parse(str(v["verification_uri_complete"]))
	if e != nil {
		return bad()
	}
	for _, u := range []*url.URL{a, b} {
		if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(u.String(), "\\") || strings.IndexFunc(u.String(), unicode.IsSpace) >= 0 {
			return bad()
		}
	}
	q, e := url.ParseQuery(b.RawQuery)
	if e != nil || a.RawQuery != "" || a.ForceQuery || strings.Contains(a.String(), "#") || strings.Contains(b.String(), "#") || !strings.EqualFold(a.Host, b.Host) || a.EscapedPath() != b.EscapedPath() || len(q) != 1 || len(q["request_id"]) != 1 || !idValid(q.Get("request_id"), "dvr") {
		return bad()
	}
	return a.String(), b.String(), nil
}

type deviceClock struct {
	now     func() time.Duration
	wait    func(context.Context, time.Duration) error
	request func(context.Context, string, map[string]string, time.Duration) (int, object, error)
}

func waitContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
func deviceForm(h *http.Client, api string) func(context.Context, string, map[string]string, time.Duration) (int, object, error) {
	return func(ctx context.Context, path string, values map[string]string, timeout time.Duration) (int, object, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		form := url.Values{}
		for k, v := range values {
			form.Set(k, v)
		}
		r, e := http.NewRequestWithContext(ctx, "POST", api+path, strings.NewReader(form.Encode()))
		if e != nil {
			return 0, nil, errors.New("Device transport unavailable")
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response, e := h.Do(r)
		if e != nil {
			return 0, nil, errors.New("Device transport unavailable")
		}
		defer response.Body.Close()
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			return 0, nil, errors.New("Device redirect refused")
		}
		raw, e := io.ReadAll(io.LimitReader(response.Body, 32769))
		if e != nil {
			return 0, nil, errors.New("Device transport unavailable")
		}
		if len(raw) > 32768 {
			return 0, nil, errors.New("invalid Device response")
		}
		v, e := decodeJSON(raw, false)
		if e != nil || obj(v) == nil {
			return 0, nil, errors.New("invalid Device response")
		}
		return response.StatusCode, obj(v), nil
	}
}

type deviceGrant struct {
	token, patID, userID string
}

// Only the public identifier from an authenticated response may enter diagnostics.
func revokeHint(id string) string {
	if idValid(id, "pat") {
		return "In Aimount Console → Personal access tokens, manually revoke the unsaved token " + id + "."
	}
	return "In Aimount Console → Personal access tokens, check for a newly issued token from this login and revoke it manually if present."
}

func deviceLogin(ctx context.Context, api string, errOut io.Writer, scope string) (deviceGrant, error) {
	u, e := url.Parse(api)
	if e != nil || u.Scheme != "https" {
		return deviceGrant{}, errors.New("Device Flow requires validated HTTPS, including locally")
	}
	h := boundedHTTP()
	defer h.CloseIdleConnections()
	request := deviceForm(h, api)
	form := map[string]string{"client_id": "aimount-app-cli", "scope": scope}
	status, device, e := request(ctx, "/v0/oauth/device/authorization", form, 15*time.Second)
	if ctx.Err() != nil {
		return deviceGrant{}, commandError("cancelled", "Device login cancelled before authorization; no local publication", 3)
	}
	if e != nil {
		return deviceGrant{}, e
	}
	expires, validExpires := exactInt(device["expires_in"], 600, 1)
	interval, validInterval := exactInt(device["interval"], maxSafe, 5)
	if status < 200 || status >= 300 || !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(str(device["device_code"])) || !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}(?:-[BCDFGHJKLMNPQRSTVWXZ]{4}){2}$`).MatchString(str(device["user_code"])) || !validExpires || !validInterval {
		return deviceGrant{}, errors.New("Device authorization failed")
	}
	ordinary, complete, e := verificationURIs(device)
	if e != nil {
		return deviceGrant{}, e
	}
	if scope == "app_create" {
		fmt.Fprintln(errOut, "Review App creation access in your browser. This replaces the saved CLI session for this API.")
	} else {
		fmt.Fprintln(errOut, "Review Development access in your browser, including App creation, configuration, provider keys, webhook destinations and signing secrets. App API keys can grant access to user data.")
	}
	fmt.Fprintf(errOut, "Open %s\nEnter %s\nOr open %s\n", ordinary, str(device["user_code"]), complete)
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	cmd := exec.CommandContext(ctx, opener, complete)
	if e := cmd.Start(); e != nil {
		fmt.Fprintln(errOut, "Open the verification link manually.")
	} else {
		go func() {
			if e := cmd.Wait(); e != nil {
				fmt.Fprintln(errOut, "Open the verification link manually.")
			}
		}()
	}
	start := time.Now()
	device["expires_in"] = expires
	device["interval"] = interval
	defer func() { device["device_code"] = "" }()
	return exchange(ctx, device, deviceClock{now: func() time.Duration { return time.Since(start) }, wait: waitContext, request: request}, scope)
}
func exchange(ctx context.Context, device object, clock deviceClock, scope string) (deviceGrant, error) {
	expires, ok := exactInt(device["expires_in"], 600, 1)
	if !ok {
		return deviceGrant{}, errors.New("Device authorization failed")
	}
	intervalN, ok := exactInt(device["interval"], maxSafe, 5)
	if !ok {
		return deviceGrant{}, errors.New("Device authorization failed")
	}
	lifetime := time.Duration(expires) * time.Second
	deadline := clock.now() + lifetime
	// Intervals beyond the original lifetime cannot produce another attempt.
	interval := lifetime
	if intervalN <= expires {
		interval = time.Duration(intervalN) * time.Second
	}
	backoff := interval
	deliveryUncertain := false
	cancel := func(patID string) (deviceGrant, error) {
		status, response, err := clock.request(context.Background(), "/v0/oauth/device/cancel", map[string]string{"client_id": "aimount-app-cli", "device_code": str(device["device_code"])}, 3*time.Second)
		message := "Device login cancelled; server cancellation may be unknown."
		if err == nil && status == http.StatusOK && response["state"] == "consumed" {
			message = "Device login cancelled after token issuance."
			if id := str(response["aimount_pat_id"]); idValid(id, "pat") {
				patID = id
			}
		}
		return deviceGrant{}, commandError("validation_failed", message+" "+revokeHint(patID), 3)
	}
	for clock.now() < deadline {
		wait := interval
		if backoff > wait {
			wait = backoff
		}
		if remaining := deadline - clock.now(); wait > remaining {
			wait = remaining
		}
		e := clock.wait(ctx, wait)
		if e != nil || ctx.Err() != nil {
			return cancel("")
		}
		if clock.now() >= deadline {
			break
		}
		timeout := 15 * time.Second
		if remaining := deadline - clock.now(); timeout > remaining {
			timeout = remaining
		}
		status, v, e := clock.request(ctx, "/v0/oauth/token", map[string]string{"client_id": "aimount-app-cli", "device_code": str(device["device_code"]), "grant_type": "urn:ietf:params:oauth:grant-type:device_code"}, timeout)
		if ctx.Err() != nil {
			return cancel(str(v["aimount_pat_id"]))
		}
		if e != nil {
			if strings.Contains(e.Error(), "redirect") || strings.Contains(e.Error(), "invalid Device response") {
				return deviceGrant{}, fmt.Errorf("%w. %s", e, revokeHint(""))
			}
			deliveryUncertain = true
			if backoff < lifetime {
				backoff *= 2
				if backoff > lifetime {
					backoff = lifetime
				}
			}
			if backoff < interval {
				backoff = interval
			}
			continue
		}
		backoff = interval
		id := str(v["aimount_pat_id"])
		if status >= 200 && status < 300 {
			_, expiresOK := exactInt(v["expires_in"], 365*86400, 1)
			token, user := str(v["access_token"]), str(v["aimount_user_id"])
			_, hasUser := v["aimount_user_id"]
			_, hasID := v["aimount_pat_id"]
			parts := patPattern.FindStringSubmatch(token)
			if v["token_type"] != "Bearer" || !expiresOK || parts == nil || hasUser && !idValid(user, "usr") || hasID && id != parts[1] {
				return deviceGrant{}, errors.New("Device token response invalid; no replacement login was started. " + revokeHint(""))
			}
			if v["scope"] != scope {
				return deviceGrant{}, errors.New("Device response did not grant all requested permissions; no local publication. " + revokeHint(id))
			}
			return deviceGrant{token: token, patID: parts[1], userID: user}, nil
		}
		switch v["error"] {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			backoff = interval
			continue
		case "temporarily_unavailable":
			if status == 429 || status == 503 {
				return deviceGrant{}, errors.New("Device service temporarily unavailable; no automatic retry or replacement login was started. " + revokeHint(""))
			}
		case "invalid_grant":
			if v["aimount_reason"] == "device_request_consumed" {
				return deviceGrant{}, errors.New("Device request already consumed; the token cannot be delivered again. " + revokeHint(id))
			}
		case "access_denied":
			return deviceGrant{}, commandError("validation_failed", "Device consent denied", 3)
		}
		return deviceGrant{}, errors.New("Device exchange failed. " + revokeHint(""))
	}
	if deliveryUncertain {
		return deviceGrant{}, errors.New("Device request expired after a lost response. " + revokeHint(""))
	}
	return deviceGrant{}, errors.New("Device request expired")
}
