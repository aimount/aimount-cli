package cli

import (
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
)

var connectionETag = regexp.MustCompile(`^"[!#-~]{1,126}"$`)

func connectionSnapshot(m object, tag string) (object, error) {
	bad := &APIError{Status: 200, Code: "invalid_response"}
	connections := list(m["connections"])
	if !connectionETag.MatchString(tag) || len(connections) == 0 || len(connections) > 100 {
		return nil, bad
	}
	items := make([]any, 0, len(connections))
	ids, slugs := map[string]bool{}, map[string]bool{}
	for _, v := range connections {
		n := obj(v)
		id, slug := str(n["id"]), str(n["slug"])
		name, model := str(n["name"]), str(n["model"])
		if !idValid(id, "nod") || ids[id] || !nameRE.MatchString(slug) || slugs[slug] || strings.TrimSpace(name) == "" || len(name) > 1024 || strings.TrimSpace(model) == "" || len(model) > 256 {
			return nil, bad
		}
		ids[id], slugs[slug] = true, true
		if n["provider"] == "custom" || n["provider"] == "openai_compatible" {
			base := str(n["base_url"])
			u, err := url.Parse(base)
			if err != nil || len(base) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(base, "?#\\") {
				return nil, bad
			}
		} else if n["provider"] != "openai" || n["base_url"] != nil {
			return nil, bad
		}
		_, configured := n["configured"].(bool)
		_, revoked := n["revoked"].(bool)
		version, versionOK := exactInt(n["version"], maxSafe, 0)
		previous, previousOK := exactInt(n["previous_runs"], maxSafe, 0)
		if !configured || !revoked || !versionOK || !previousOK || n["credential_mode"] != "api_key" && n["credential_mode"] != "none" {
			return nil, bad
		}
		item := fields(n, "id", "slug", "name", "provider", "model", "base_url", "credential_mode", "configured", "revoked")
		item["version"], item["previous_runs"] = version, previous
		items = append(items, item)
	}
	return object{"etag": tag, "connections": items}, nil
}

func (r *runner) model(client *Client, o Options, app, env string) (object, error) {
	action, selector := o.Args[0], o.Args[1]
	models := managementBase + "apps/" + app + "/environments/" + env + "/models/"
	base := models + selector + "/connections"
	status := o.suggest("model info "+selector+" --app id:"+app+" --env id:"+env, "")
	snapshot, err := client.request(r.ctx, "GET", base+"/status", "", "")
	if err != nil {
		return nil, err
	}
	items := list(snapshot["connections"])
	if o.Connection != "" {
		items = nil
		for _, item := range list(snapshot["connections"]) {
			if obj(item)["slug"] == o.Connection {
				items = append(items, item)
			}
		}
		if len(items) == 0 {
			return nil, commandError("connection_not_found", "No saved connection has that slug. Check: "+status, 1)
		}
	}
	result := object{"app_id": app, "environment_id": env, "model": selector, "connections": items}
	if action == "info" {
		return result, nil
	}
	if len(items) != 1 {
		return nil, commandError("connection_required", "Multiple connections; select one with --connection <slug>", 1)
	}
	n := obj(items[0])
	tag := str(snapshot["etag"])
	path := base + "/" + str(n["slug"])
	if o.Output != "json" {
		row(r.errOut, "API", client.API)
		row(r.errOut, "App", app)
		row(r.errOut, "Environment", env)
		fmt.Fprintf(r.errOut, "Model: %s\nConnection: %s (%s)\n", selector, n["slug"], connectionDestination(n))
	}
	input := object{}
	if action == "replace-key" {
		if n["credential_mode"] == "none" {
			return nil, commandError("connection_unkeyed", "This connection does not use a provider key", 1)
		}
		var value string
		if o.FromEnv != "" {
			if o.FromEnv == "AIMOUNT_ACCESS_TOKEN" {
				return nil, commandError("invalid_secret", "Do not use the Aimount access token as a provider key", 1)
			}
			value = r.env[o.FromEnv]
		} else {
			value, err = r.askSecret("New provider API key:", o)
			if err != nil {
				return nil, err
			}
		}
		if value == client.token || !validSecret(value) {
			return nil, commandError("invalid_secret", "Supply a nonempty provider key of at most 16 KiB through --from-env or hidden terminal input", 1)
		}
		input["api_key"] = value
	}
	if action == "test" || o.TestKey {
		warning := "This sends a request to the saved provider and may incur charges."
		if o.TestKey {
			warning = "This sends the new key to Aimount and the saved provider for a test and may incur charges."
		}
		fmt.Fprintln(r.errOut, warning)
		if err = r.confirm("Test the connection?", o, o.Yes); err != nil {
			return nil, err
		}
		if _, err = client.requestWithTag(r.ctx, "POST", path+"/test", wire(input), "", tag); err != nil {
			return nil, connectionError(err, status)
		}
		result["tested"] = true
		if action == "test" {
			return result, nil
		}
	}
	if err = r.confirm("Replace the saved provider key for this connection?", o, o.Yes); err != nil {
		return nil, err
	}
	stamp, err := client.serverTime()
	if err != nil {
		return nil, commandError("server_time_unavailable", "Server time unavailable; replacement not sent", 1)
	}
	key := "m2." + strconv.FormatInt(stamp, 10) + "." + uuid()
	input["expected_version"] = n["version"]
	body := wire(input)
	retried := false
	for {
		ack, err := client.requestWithTag(r.ctx, "POST", path+"/replace-key", body, key, tag)
		if err == nil {
			result["replaced"], result["model_id"] = true, ack["model_id"]
			break
		}
		a, ok := err.(*APIError)
		unknown := commandError("replacement_unknown", "Key replacement outcome unknown. Before taking further action, check: "+status, 1)
		if !ok || !a.Unknown {
			if retried && (!ok || a.Status != 412) {
				return nil, unknown
			}
			return nil, connectionError(err, status)
		}
		if o.NonInteractive || r.confirmRetry(o, a) != nil {
			return nil, unknown
		}
		retried = true
	}
	// Never describe a stale count as current or retry a confirmed write if a
	// follow-up read fails. Re-read by immutable Model and Connection IDs.
	result["connections"] = []any{}
	fresh, err := client.request(r.ctx, "GET", models+"id:"+str(result["model_id"])+"/connections/status", "", "")
	if err == nil {
		for _, item := range list(fresh["connections"]) {
			if obj(item)["id"] == n["id"] {
				result["connections"] = []any{item}
				return result, nil
			}
		}
	}
	result["status_unavailable"] = true
	return result, nil
}

func connectionError(err error, status string) error {
	if a, ok := err.(*APIError); ok && a.Status == 412 {
		return commandError("connection_changed", "Connection or key changed. Review the current target: "+status, 2)
	}
	return err
}

func connectionDestination(n object) string {
	destination := str(n["provider"]) + " / " + str(n["model"])
	if base := str(n["base_url"]); base != "" {
		destination += " at " + base
	}
	return textValue(destination)
}

func printModel(out io.Writer, command string, v object, o Options) {
	fmt.Fprintln(out, "Model:", v["model"])
	if v["tested"] == true {
		fmt.Fprintln(out, "Connection test succeeded.")
	}
	if v["replaced"] == true {
		fmt.Fprintln(out, "Provider key replaced.")
	}
	if v["status_unavailable"] == true {
		fmt.Fprintln(out, "Current status unavailable. Keep the previous key active and check:", o.suggest("model info id:"+str(v["model_id"])+" --app id:"+str(v["app_id"])+" --env id:"+str(v["environment_id"]), ""))
	}
	items := objects(v["connections"])
	if len(items) == 0 || command == "model test" {
		return
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprint(table, "CONNECTION\tPROVIDER / MODEL\tKEY\tPREVIOUS RUNS")
	if o.Verbose {
		fmt.Fprint(table, "\tVERSION\tID")
	}
	fmt.Fprintln(table)
	pending := false
	for _, n := range items {
		state := "Not configured"
		switch {
		case n["revoked"] == true:
			state = "Revoked"
		case n["credential_mode"] == "none":
			state = "Not required"
		case n["configured"] == true:
			state = "Configured"
		}
		unit := "active Runs"
		if numberIs(n["previous_runs"], 1) {
			unit = "active Run"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%v %s", projectLabel(n, false), connectionDestination(n), state, n["previous_runs"], unit)
		if o.Verbose {
			fmt.Fprintf(table, "\t%v\t%s", n["version"], n["id"])
		}
		fmt.Fprintln(table)
		pending = pending || !numberIs(n["previous_runs"], 0)
	}
	table.Flush()
	if pending {
		fmt.Fprintln(out, "Keep previous keys active at the provider while Runs still depend on them.")
	}
	fmt.Fprintln(out, "Counts cover only these Connections. Check other uses before revoking a key at the provider.")
}
