package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	assistantEnv = "AIMOUNT_ASSISTANT_ENVIRONMENT_ID"
	assistantKey = "AIMOUNT_ASSISTANT_API_KEY"
	toolSecret   = "AIMOUNT_ASSISTANT_TOOL_SECRET"
	eventSecret  = "AIMOUNT_ASSISTANT_EVENT_SECRET"
)

func (r *runner) dev(c *Client, o Options, target, team, identity object) (object, error) {
	app := str(obj(target["app"])["id"])
	env := str(obj(target["environment"])["id"])
	dev := obj(team["dev"])
	if o.ForwardTo == "" {
		o.ForwardTo = str(dev["forward_to"])
	}
	if o.EventsTo == "" {
		o.EventsTo = str(dev["events_to"])
	}
	if err := noPendingPull(o.Root); err != nil {
		return nil, err
	}
	stack, events, skipped, err := r.devStack(o, team)
	if err != nil {
		return nil, err
	}
	if skipped {
		fmt.Fprintln(r.errOut, "Warning: Skipping hosted webhook addresses for Personal. Only local receivers can receive deliveries.")
	}
	grants := obj(obj(identity["authentication"])["management"])
	created := env == ""
	local := wire(stack)
	var unconfigured []string
	forward := o.ForwardTo != "" || o.EventsTo != ""
	if forward && obj(grants["resources"])["webhook_endpoint"] != true {
		return nil, commandError("permission_denied", "Personal delivery requires webhook_endpoint", 1)
	}
	if env == "" {
		if target["personal_enabled"] != true {
			return nil, commandError("personal_disabled", "This App does not allow new Personal Environments", 1)
		}
		if grants["app"] != "write" && grants["app"] != "full" {
			return nil, commandError("permission_denied", "Creating your Personal requires App write", 1)
		}
		prompt := "Create your Personal for "
		if stack != nil {
			prompt = "Create your Personal and review the local Stack for "
		}
		if err := r.confirm(prompt+app+" at "+textValue(c.API)+"?", o, false); err != nil {
			return nil, err
		}
		var source string
		var include []any
		if options := list(target["sources"]); stack == nil && len(options) > 0 {
			options = append(options, object{"id": "empty", "name": "Start empty"})
			selected, err := r.selectItem(options, "Choose a configuration snapshot without secrets or user data, or start empty", o, false)
			if err != nil {
				return nil, err
			}
			if selected["id"] != "empty" {
				source = str(selected["id"])
				marks, err := c.request(r.ctx, "GET", managementBase+"apps/"+app+"/environments/"+source+"/local", "", "")
				if err != nil {
					problem, ok := err.(*APIError)
					if !ok || problem.Status != 403 && problem.Status != 404 {
						return nil, err
					}
					if err := r.confirm("Source configuration unavailable. Create an empty Personal instead?", o, false); err != nil {
						return nil, err
					}
					source = ""
				} else {
					if list(marks["resources"]) == nil {
						return nil, &APIError{Status: 200, Code: "invalid_response"}
					}
					for _, mark := range objects(marks["resources"]) {
						kind, slug := str(mark["kind"]), str(mark["slug"])
						if !slices.Contains([]string{"agent", "model", "tool", "access", "storage"}, kind) || kind != "access" && !nameRE.MatchString(slug) || kind == "access" && slug != "" {
							return nil, &APIError{Status: 200, Code: "invalid_response"}
						}
						answer, err := r.ask("Local "+kind+" "+slug+" is excluded. Include its configuration? [y/N]", o)
						if err != nil {
							return nil, err
						}
						if strings.EqualFold(answer, "y") {
							include = append(include, fields(mark, "kind", "slug"))
						}
					}
				}
			}
		}
		slug, err := r.ask("Personal slug:", o)
		if err != nil {
			return nil, err
		}
		if !nameRE.MatchString(slug) {
			return nil, commandError("invalid_slug", "Enter a valid Personal slug", 1)
		}
		path := managementBase + "apps/" + app + "/environments"
		input := object{"type": "personal", "slug": slug}
		if stack != nil {
			inputs := bindStackInputs(stack)
			input["graph"] = stack
			var needed []stackInput
			for _, key := range slices.Sorted(maps.Keys(inputs)) {
				n := inputs[key]
				fmt.Fprintln(r.errOut, "Connection", key, n.connection["provider"], textValue(keyOrigin(n.connection)), n.locator)
				if obj(grants["resources"])["provider_credentials"] != true || c.API != defaultAPI && o.API == "" {
					unconfigured = append(unconfigured, key)
					continue
				}
				if _, present := r.env[n.locator]; !present {
					answer, err := r.ask("Enter missing "+n.locator+" now? [y/N; skip to configure later]", o)
					if err != nil {
						return nil, err
					}
					if !strings.EqualFold(answer, "y") {
						unconfigured = append(unconfigured, key)
						continue
					}
				}
				needed = append(needed, n)
			}
			for _, kind := range []string{"models", "tools", "agents", "storages", "access"} {
				if entries := sortedKeys(obj(stack[kind])); len(entries) > 0 {
					fmt.Fprintln(r.errOut, kind, strings.Join(entries, ", "))
				}
			}
			if err := r.confirm("Create Personal "+slug+" with this configuration and the selected keys?", o, false); err != nil {
				return nil, err
			}
			if len(needed) > 0 {
				values, err := r.stackValues(needed, o, c.token)
				if err != nil {
					return nil, err
				}
				input["credentials"] = values
			}
		}
		if source != "" {
			input["from_environment_id"] = source
			if len(include) > 0 {
				input["include_local"] = include
			}
		}
		body, key := wire(input), uuid()
		if len(body) > 16<<20 {
			return nil, commandError("payload_too_large", "Initial Stack exceeds 16 MiB", 1)
		}
		for retry := false; ; retry = true {
			ack, err := c.request(r.ctx, "POST", path, body, key)
			if err == nil && ack["slug"] == slug {
				env = str(ack["id"])
				break
			}
			problem, ok := err.(*APIError)
			if !retry && ok && source != "" && (problem.Status == 403 || problem.Status == 404) {
				if err := r.confirm("Snapshot unavailable. Create an empty Personal instead?", o, false); err != nil {
					return nil, err
				}
				delete(input, "from_environment_id")
				delete(input, "include_local")
				body, key = wire(input), uuid()
				ack, err = c.request(r.ctx, "POST", path, body, key)
				if err == nil && ack["slug"] == slug {
					env = str(ack["id"])
					break
				}
				problem, ok = err.(*APIError)
			}
			if err != nil && !retry && (!ok || !problem.Unknown) {
				return nil, err
			}
			if !ok || !problem.Unknown || r.confirmRetry(o, problem) != nil {
				return nil, commandError("personal_create_unknown", "Creation unconfirmed. Check the Personal in Console before retrying.", 1)
			}
		}
	}
	result := object{"app_id": app, "environment_id": env}
	var baseline string
	if created && stack != nil {
		if len(unconfigured) > 0 {
			fmt.Fprintln(r.errOut, "Unconfigured Connections:", strings.Join(unconfigured, ", "), "— set provider variables and run aimount apply --env id:"+env)
		}
		if team["generate"] != nil {
			if _, err := generateTypes(r.ctx, o, stack, team); err != nil {
				return nil, err
			}
		}
		if !o.NoWatch {
			path := managementBase + "apps/" + app + "/environments/" + env + "/stack/plan"
			raw, err := c.request(r.ctx, "POST", path, wire(object{"graph": stack, "prune": false}), "")
			if err != nil {
				return nil, err
			}
			plan, err := stackResponse(raw, app, env, true)
			if err != nil {
				return nil, err
			}
			baseline = str(plan["state"])
			if len(baseline) != 64 || plan["changed"] == true && len(unconfigured) == 0 {
				return nil, commandError("stack_read_set_conflict", "Console changed the new Personal. Review the saved configuration before restarting dev.", 2)
			}
		}
	} else if stack != nil {
		baseline, err = r.devSync(c, o, app, env, stack, team, "")
		if err != nil {
			return nil, err
		}
	}
	if forward {
		if err := r.confirm("Forward signed deliveries for "+env+" (Tools: "+textValue(o.ForwardTo)+", Events: "+textValue(o.EventsTo)+")?", o, o.Yes); err != nil {
			return nil, err
		}
	}
	if err := r.devCredentials(c, o, app, env, str(dev["env_file"]), obj(grants["resources"])); err != nil {
		return nil, err
	}
	if stack != nil && !o.NoWatch {
		ctx, cancel := context.WithCancel(r.ctx)
		defer cancel()
		watch := *r
		watch.ctx = ctx
		watchClient := *c
		if !forward {
			return result, watch.watchStack(&watchClient, o, app, env, local, baseline, team, events)
		}
		done := make(chan error, 1)
		go func() { done <- watch.watchStack(&watchClient, o, app, env, local, baseline, team, events); cancel() }()
		receiver := *r
		receiver.ctx = ctx
		err := receiver.receive(c, o, app, env, str(obj(identity["principal"])["user_id"]), events)
		cancel()
		if watchErr := <-done; watchErr != nil {
			return nil, watchErr
		}
		return result, err
	}
	if forward {
		return result, r.receive(c, o, app, env, str(obj(identity["principal"])["user_id"]), events)
	}
	return result, nil
}

func (r *runner) devStack(o Options, team object) (object, []any, bool, error) {
	if err := noPendingPull(o.Root); err != nil {
		return nil, nil, false, err
	}
	layer := ""
	if _, err := os.Lstat(filepath.Join(o.Root, "environments/local")); !os.IsNotExist(err) || obj(team["environments"])["local"] != nil {
		layer = "local"
	}
	stack, config, err := readEnvironment(r.ctx, o.Root, layer, map[string]pullEntry{})
	if err != nil {
		return nil, nil, false, err
	}
	if wire(config) != wire(team) {
		return nil, nil, false, commandError("local_changed", "aimount.yaml changed; restart dev to review the target and receivers", 2)
	}
	settings := obj(stack["app"])
	skipped := settings["tool_endpoint"] != nil || settings["event_endpoint"] != nil
	events := list(obj(settings["event_endpoint"])["events"])
	delete(settings, "tool_endpoint")
	delete(settings, "event_endpoint")
	if len(settings) == 0 {
		delete(stack, "app")
	}
	if len(settings)+len(obj(stack["models"]))+len(obj(stack["agents"]))+len(obj(stack["tools"]))+len(obj(stack["storages"])) == 0 && stack["access"] == nil {
		stack = nil
	}
	return stack, events, skipped, nil
}

func (r *runner) devSync(c *Client, o Options, app, env string, stack, team object, baseline string) (string, error) {
	o.WatchState = baseline
	result, err := r.syncStack(c, o, app, env, stack, c.API != defaultAPI && o.API == "")
	if err != nil {
		return "", err
	}
	state := str(result["state"])
	if len(state) != 64 {
		return "", commandError("invalid_response", "Cannot establish Personal watch state", 1)
	}
	if team["generate"] != nil {
		if _, err := generateTypes(r.ctx, o, stack, team); err != nil {
			return "", err
		}
	}
	return state, nil
}

func (r *runner) watchStack(c *Client, o Options, app, env, local, baseline string, team object, events []any) error {
	invalid := false
	for waitContext(r.ctx, time.Second) == nil {
		stack, next, _, err := r.devStack(o, team)
		if r.ctx.Err() != nil {
			return nil
		}
		if e, ok := err.(*CommandError); ok {
			return e
		}
		if err != nil || stack == nil {
			if !invalid {
				fmt.Fprintln(r.errOut, "Invalid or empty Stack. Keeping the last saved configuration.")
			}
			invalid = true
			continue
		}
		invalid = false
		if wire(next) != wire(events) {
			return commandError("local_changed", "Event selection changed; restart dev to confirm delivery", 2)
		}
		if wire(stack) == local {
			continue
		}
		local = wire(stack)
		baseline, err = r.devSync(c, o, app, env, stack, team, baseline)
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) devCredentials(c *Client, o Options, app, env, name string, grants object) error {
	if name == "" {
		name = ".env.local"
		if filepath.Base(o.Root) == "aimount" {
			name = "../.env.local"
		}
	}
	base := filepath.Dir(o.Root)
	o.SecretFile = filepath.Join(o.Root, name)
	rel, err := filepath.Rel(base, o.SecretFile)
	if err != nil || !filepath.IsLocal(rel) || managedPath(base, rel) != nil || !strings.HasPrefix(filepath.Base(rel), ".env") || strings.ContainsAny(c.API, "$#'\"`\\") {
		return commandError("credential_file_unavailable", "Choose a safe .env file within the project", 1)
	}
	d, err := r.destination(o, true)
	if err != nil {
		return err
	}
	defer d.close()
	file, err := parseDotenv(d.before, app)
	if err != nil {
		return err
	}
	mismatch := commandError("dotenv_environment_mismatch", "Verify the API and Personal in the dotenv file before continuing", 1)
	if id := file.values[assistantEnv]; id != "" && id != env {
		return mismatch
	}
	if api := file.values["AIMOUNT_API_URL"]; api != "" {
		if normal, e := normalizeAPI(api); e != nil || normal != c.API {
			return mismatch
		}
	}
	path := managementBase + "apps/" + app + "/environments/" + env
	var missing []string
	if grants["app_credentials"] == true {
		items, err := c.pages(r.ctx, path+"/keys")
		if err != nil {
			return err
		}
		present := file.values[assistantKey]
		found := false
		for _, v := range items {
			id := str(obj(v)["id"])
			if !credentialIDValid(id) {
				return &APIError{Status: 200, Code: "invalid_response"}
			}
			if strings.HasPrefix(present, "aim_runtime_"+id+"_") {
				found = true
			}
		}
		if present != "" && !found {
			return mismatch
		}
		if present == "" {
			missing = append(missing, assistantKey)
		}
	} else if file.values[assistantKey] != "" && file.values[assistantEnv] == "" {
		return mismatch
	}
	for _, channel := range []struct{ url, key string }{{o.ForwardTo, toolSecret}, {o.EventsTo, eventSecret}} {
		if channel.url == "" {
			continue
		}
		if file.values[channel.key] != "" {
			if file.values[assistantEnv] == "" {
				return mismatch
			}
			continue
		}
		if grants["webhook_secrets"] == true {
			missing = append(missing, channel.key)
		}
	}
	if len(missing) == 0 || o.NonInteractive {
		return nil
	}
	answer, err := r.ask("Issue "+strings.Join(missing, ", ")+" for "+env+" and save with the API and Environment in "+displayPath(o.SecretFile)+"? [y/N]", o)
	if err != nil || !strings.EqualFold(answer, "y") {
		return err
	}
	settings := map[string]string{assistantEnv: env, "AIMOUNT_API_URL": c.API}
	var issued []string
	var issueErr error
	for _, key := range missing {
		id, value, e := r.issueEnvironment(c, app, env, "aimount dev "+uuid(), key, false)
		if e != nil {
			issueErr = e
			break
		}
		issued = append(issued, id)
		settings[key] = value
	}
	if len(issued) > 0 {
		if !d.publish(r.ctx, file.merge(settings)) {
			return commandError("credential_file_unconfirmed", "Saving credentials unconfirmed. Reconcile IDs in Console: "+strings.Join(issued, ", "), 1)
		}
		fmt.Fprintln(r.errOut, "Saved Personal credentials in", displayPath(o.SecretFile))
	}
	return issueErr
}

func (r *runner) issueEnvironment(c *Client, app, env, name, key string, quotasWrite bool) (string, string, error) {
	if r.ctx.Err() != nil {
		return "", "", commandError("cancelled", "Cancelled before issuing credential", 3)
	}
	api := key == assistantKey
	path := credentialPath(env, app, key)
	group := webhookSecrets
	if api {
		group = apiKeys
	}
	recovery := group + " list id:" + app + " --env id:" + env
	if key == eventSecret {
		recovery += " --channel events"
	}
	hint := (Options{API: c.API}).suggest(recovery)
	unknown := commandError("credential_create_unknown", "Issuance unconfirmed. Check IDs before another attempt: "+hint, 1)
	body := object{"name": name}
	if api {
		quotas := "read"
		if quotasWrite {
			quotas = "write"
		}
		body["permissions"] = object{"sessions": "full", "users": "full", "user_tokens": true, "memory": "full", "files": "none", "agents": "read", "quotas": quotas}
	}
	m, err := c.request(r.ctx, "POST", path, wire(body), "")
	if err != nil {
		if problem := refusal(err); problem != nil {
			return "", "", problem
		}
		return "", "", unknown
	}
	id := str(m["id"])
	value, prefix := str(m["secret"]), "whsec_"
	if api {
		if m["environment_id"] != env {
			return "", "", unknown
		}
		value, prefix = str(m["token"]), "aim_runtime_"+id+"_"
	} else if m["name"] != name {
		return "", "", unknown
	}
	encoded, ok := strings.CutPrefix(value, prefix)
	decoded, e := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if !credentialIDValid(id) || api && !ok {
		return "", "", unknown
	}
	if !ok || len(encoded) != 43 || e != nil || len(decoded) != 32 {
		return "", "", deliveryError(object{"id": id, "app_id": app})
	}
	return id, value, nil
}
