package cli

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Only the server knows whether a saved webhook or provider credential can be reused.
func (r *runner) planStack(o Options, client *Client, path string, g graph, project object) (object, error) {
	preview := func() (object, error) {
		plan, err := client.request(r.ctx, "POST", path+"/plan", wire(object{"graph": g, "prune": true}), "")
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			for _, field := range apiErr.Fields {
				var i, j int
				if field.Code != "credential_revoked" {
					continue
				}
				if n, e := fmt.Sscanf(field.Path, "graph.models[%d].spec.connections[%d]", &i, &j); n == 2 && e == nil && i >= 0 && i < len(g.Models) {
					model := g.Models[i]
					connections := objects(obj(model["spec"])["connections"])
					if j >= 0 && j < len(connections) {
						next := o.suggest("model replace-key "+str(model["slug"])+" --connection "+str(connections[j]["slug"]), str(project["id"]))
						return nil, commandError("credential_revoked", "Provider key revoked. To replace it explicitly, run: "+next, 1)
					}
				}
			}
		}
		return plan, err
	}
	plan, err := preview()
	if err != nil || o.Command != "apply" || o.NonInteractive || len(list(plan["missing_tool_endpoints"])) == 0 {
		return plan, err
	}
	fmt.Fprintf(r.errOut, "API: %s\nProject: %s (%s)\n", textValue(client.API), textValue(str(project["name"])), project["id"])
	changed := false
	answers := map[string]string{}
	for _, input := range g.inputs {
		if input.url == nil || input.url["url"] != nil {
			continue
		}
		for _, slug := range list(plan["missing_tool_endpoints"]) {
			if input.parent["slug"] != slug {
				continue
			}
			value, asked := answers[input.locator]
			if !asked {
				value, err = r.ask(fmt.Sprintf("Webhook URL for %s (%s, optional; Enter to skip):", slug, input.locator), o)
				if err != nil {
					return nil, err
				}
				if value != "" {
					if err = caught(func() { endpoint(value, input.locator) }); err != nil {
						return nil, err
					}
				}
				answers[input.locator] = value
			}
			if value != "" {
				input.url["url"] = value
				changed = true
			}
		}
	}
	if changed {
		return preview()
	}
	return plan, nil
}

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

// Never treat a server string as a local environment variable name. Match the
// reviewed target to a declaration in this exact, already parsed local graph.
func requiredInputs(g graph, plan object, env map[string]string) ([]stackInput, error) {
	ids := map[string]string{}
	for _, b := range objects(obj(plan["read_set"])["bindings"]) {
		if b["kind"] == "model" {
			ids[str(b["slug"])] = str(b["id"])
		}
	}
	type target struct{ model, connection string }
	candidates := map[target]stackInput{}
	for _, p := range g.inputs {
		if p.url != nil {
			continue
		}
		slug := str(p.parent["slug"])
		if id := ids[slug]; id != "" {
			slug = id
		}
		candidates[target{slug, p.target}] = p
	}
	var required []stackInput
	var summary []any
	for _, change := range objects(plan["changes"]) {
		for _, review := range objects(change["credential_review"]) {
			if review["action"] != "replace" {
				continue
			}
			model := str(change["id"])
			if model == "" {
				model = str(change["slug"])
			}
			t := target{model, str(review["target"])}
			input, ok := candidates[t]
			if !ok || change["kind"] != "model" {
				return nil, errors.New("Unexpected provider key request in plan")
			}
			delete(candidates, t)
			conn := input.connection
			origin := keyOrigin(conn)
			source := "not provided"
			if value, present := env[input.locator]; present {
				source = "environment"
				if !validSecret(value) {
					source = "invalid"
				}
			}
			summary = append(summary, object{"var": input.locator, "source": source, "model": input.parent["slug"], "connection": input.target, "provider": conn["provider"], "origin": textValue(origin)})
			required = append(required, input)
		}
	}
	if len(summary) > 0 {
		plan["required_secrets"] = summary
	}
	return required, nil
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
