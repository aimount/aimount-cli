package cli

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Only the server knows whether a saved webhook or provider credential can be reused.
func (r *runner) planStack(o Options, client *Client, path string, g graph, project object, implicitCustom bool) (object, []stackInput, error) {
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
	for first := true; ; first = false {
		plan, err := preview()
		if err != nil {
			return nil, nil, err
		}
		needed, err := requiredInputs(g, plan, r.env)
		if err != nil {
			return nil, nil, err
		}
		optional := missingWebhooks(g, plan)
		if o.Command != "apply" {
			return plan, needed, nil
		}
		if o.Output != "json" {
			if !first {
				fmt.Fprintln(r.errOut, "Updated plan:")
			}
			if len(list(plan["changes"])) > 0 {
				paged, err := pageText(r.ctx, r.in, r.errOut, r.env, o, semantic(plan, o.Verbose), true)
				if err != nil {
					return nil, nil, err
				}
				if paged {
					fmt.Fprint(r.errOut, planSummary(plan))
				}
			} else if len(optional) > 0 {
				// The optional answer can turn this preview into a change. Only the receipt reports success.
				fmt.Fprintln(r.errOut, "  No pending changes with the current inputs.")
				fmt.Fprint(r.errOut, webhookNotices(plan))
			}
			if o.Prune && len(list(plan["changes"])) > 0 {
				fmt.Fprintln(r.errOut, "Whole Project: --prune allows irreversible deletion of omitted resources, even from a partial directory.")
			}
		}
		if err := guardApply(o, plan, project); err != nil {
			return nil, nil, err
		}
		if implicitCustom {
			for _, p := range needed {
				if _, provided := r.env[p.locator]; provided {
					return nil, nil, explicitAPIRequired()
				}
			}
		}
		if first && !o.NonInteractive && len(optional) > 0 {
			changed, err := r.askWebhooks(optional, o)
			if err != nil {
				return nil, nil, err
			}
			if changed {
				continue // Only the refreshed read set can be approved.
			}
		}
		return plan, needed, nil
	}
}

func guardApply(o Options, plan, project object) error {
	if !o.Prune {
		var deletions []string
		for _, change := range objects(plan["changes"]) {
			if change["operation"] == "DELETE" {
				deletions = append(deletions, str(change["kind"])+"/"+str(change["slug"]))
			}
		}
		if len(deletions) > 0 {
			return commandError("stack_prune_required", "Would irreversibly delete "+strings.Join(deletions, ", ")+". Review with "+o.next("plan", project)+". Only if intended, run: "+o.next("apply --prune", project), 1)
		}
	}
	if o.RequireEmpty {
		readSet := obj(plan["read_set"])
		if len(list(readSet["resources"])) != 0 || len(list(readSet["bindings"])) != 0 {
			return commandError("stack_not_empty", "Project already has Stack resources or bindings; apply was not sent", 2)
		}
		if len(list(plan["changes"])) == 0 {
			return commandError("stack_plan_empty", "The empty Project plan contains no changes; apply was not sent", 1)
		}
	}
	return nil
}

func missingWebhooks(g graph, plan object) map[string][]stackInput {
	missing := map[string]bool{}
	for _, slug := range list(plan["missing_tool_endpoints"]) {
		missing[str(slug)] = true
	}
	groups := make(map[string][]stackInput)
	for _, input := range g.inputs {
		if input.url == nil || input.url["url"] != nil || !missing[str(input.parent["slug"])] {
			continue
		}
		groups[input.locator] = append(groups[input.locator], input)
		plan["optional_inputs"] = append(list(plan["optional_inputs"]), object{"app": input.parent["slug"], "var": input.locator})
	}
	return groups
}

func (r *runner) askWebhooks(groups map[string][]stackInput, o Options) (bool, error) {
	changed := false
	for _, locator := range slices.Sorted(maps.Keys(groups)) {
		var apps []string
		for _, input := range groups[locator] {
			apps = append(apps, str(input.parent["slug"]))
		}
		value, err := r.ask(fmt.Sprintf("Webhook URL for %s (%s, optional)\nServer Tool calls need this URL. Press Enter to skip:", strings.Join(apps, ", "), locator), o)
		if err != nil {
			return false, err
		}
		if value == "" {
			continue
		}
		if err := caught(func() { endpoint(value, locator) }); err != nil {
			return false, err
		}
		for _, input := range groups[locator] {
			input.url["url"] = value
		}
		changed = true
	}
	return changed, nil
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
