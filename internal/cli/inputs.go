package cli

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

func keyOrigin(connection object) string {
	if connection["provider"] == "openai" {
		return "https://api.openai.com"
	}
	u, err := url.Parse(str(connection["base_url"]))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	num, err := strconv.ParseUint(port, 10, 16)
	if err != nil || num == 0 {
		return ""
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.FormatUint(num, 10))
}

// A variable cannot double as an endpoint or a key for another host, even if
// only one Connection needs a new value in this plan.
func checkInputDestinations(inputs []stackInput) {
	origins := map[string]string{}
	for _, p := range inputs {
		destination := "webhook URL"
		if p.url == nil {
			origin := keyOrigin(p.connection)
			if origin == "" {
				fail(p.locator, "invalid provider destination")
			}
			destination = str(p.connection["provider"]) + " " + origin
		}
		if previous := origins[p.locator]; previous != "" && previous != destination {
			fail(p.locator, "different providers, hosts or input types require distinct variables")
		}
		origins[p.locator] = destination
	}
}

func checkRequired(inputs []stackInput, env map[string]string, nonInteractive bool) error {
	var fields []any
	var issues []string
	for _, p := range inputs {
		value, present := env[p.locator]
		if !present && !nonInteractive || present && validSecret(value) {
			continue
		}
		reason := "missing"
		if present {
			reason = "invalid"
		}
		fields = append(fields, object{"var": p.locator, "model": p.parent["slug"], "connection": p.target, "reason": reason})
		issues = append(issues, fmt.Sprintf("%s (%s/%s: %s)", p.locator, p.parent["slug"], p.target, reason))
	}
	if len(fields) > 0 {
		return &CommandError{Code: "secret_required", Message: "Set the required environment variables: " + strings.Join(issues, ", "), Exit: 1, Details: object{"inputs": fields}}
	}
	return nil
}

func (r *runner) fillSecrets(inputs []stackInput, o Options, accessToken string) error {
	values := map[string]string{}
	for _, p := range inputs {
		value, ok := r.env[p.locator]
		if !ok {
			value, ok = values[p.locator]
		}
		if !ok {
			entered, err := r.askSecret("Enter "+p.locator+" (hidden):", o)
			if err != nil {
				return err
			}
			value = entered
			values[p.locator] = value
		}
		if value == accessToken {
			return commandError("invalid_secret", "Do not use the Aimount access token as a provider key", 1)
		}
		p.parent["credential_changes"] = append(list(p.parent["credential_changes"]), object{"target": p.target, "action": "replace", "value": value})
	}
	return nil
}
