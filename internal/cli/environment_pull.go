package cli

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const hiddenEndpoints = "Hosted webhook settings are hidden and retained; local destinations were preserved."

func environmentPullPath(p []string) bool {
	switch len(p) {
	case 1:
		return p[0] == "app.yaml" || p[0] == "access.yaml"
	case 2:
		return slices.Contains([]string{"models", "tools", "storages"}, p[0]) && strings.HasSuffix(p[1], ".yaml") && nameRE.MatchString(strings.TrimSuffix(p[1], ".yaml"))
	case 3:
		return p[0] == "agents" && nameRE.MatchString(p[1]) && (p[2] == "agent.yaml" || p[2] == "instruction.md")
	}
	return false
}

func environmentDocuments(stack object) object {
	files := object{}
	for _, name := range []string{"app", "access"} {
		if s := obj(stack[name]); s != nil {
			files[name+".yaml"] = s
		}
	}
	for _, kind := range []string{"models", "tools", "agents", "storages"} {
		for slug, raw := range obj(stack[kind]) {
			s := maps.Clone(obj(raw))
			path := kind + "/" + slug + ".yaml"
			if kind == "agents" {
				path = "agents/" + slug + "/agent.yaml"
				files["agents/"+slug+"/instruction.md"] = str(s["instruction"])
				delete(s, "instruction")
			}
			doc := object{"kind": strings.TrimSuffix(kind, "s"), "version": 1, "slug": slug, "enabled": s["enabled"], "spec": s}
			delete(s, "enabled")
			files[path] = doc
		}
	}
	return files
}

// null deletes in merge mode. A newly authored literal null in a schema
// therefore needs replacement of the YAML document, not a merge patch.
func layerDelta(base, next object) (object, bool) {
	delta := object{}
	for k, v := range next {
		prior, present := base[k]
		if present && wire(prior) == wire(v) {
			continue
		}
		if v == nil {
			return nil, false
		}
		if child := obj(v); child != nil {
			nested, ok := layerDelta(obj(prior), child)
			if !ok {
				return nil, false
			}
			delta[k] = nested
		} else {
			delta[k] = v
		}
	}
	for k := range base {
		if _, ok := next[k]; !ok {
			delta[k] = nil
		}
	}
	return delta, true
}

func layerFiles(parent, desired object, prefix string) map[string]string {
	files := environmentDocuments(desired)
	base := environmentDocuments(parent)
	out := map[string]string{}
	for name, data := range files {
		if old, exists := base[name]; exists {
			if wire(old) == wire(data) {
				continue
			}
			if strings.HasSuffix(name, ".yaml") {
				if delta, ok := layerDelta(obj(old), obj(data)); ok {
					data = delta
				} else {
					data = maps.Clone(obj(data))
					obj(data)["override"] = "replace"
				}
			}
		}
		if strings.HasSuffix(name, ".yaml") {
			out[prefix+name] = yamlString(data)
		} else {
			out[prefix+name] = str(data)
		}
	}
	for name := range base {
		if _, ok := files[name]; !ok && strings.HasSuffix(name, ".yaml") {
			out[prefix+name] = "override: remove\n"
		}
	}
	return out
}

func portableStack(remote, local object, hidden bool) (object, error) {
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	locators := map[string]string{}
	for slug, v := range obj(local["models"]) {
		destinations := indexedMembers(obj(obj(remote["models"])[slug])["connections"], "slug")
		for _, n := range objects(obj(v)["connections"]) {
			if name := str(obj(obj(n["credentials"])["api_key"])["var"]); name != "" {
				key := "model/" + slug + "/" + str(n["slug"]) + "/key"
				next := obj(destinations[str(n["slug"])])
				if next["provider"] != n["provider"] || keyOrigin(n) == "" || keyOrigin(n) != keyOrigin(next) {
					// Reserve even a previously generated name, without reusing it for a new origin.
					key = "retired/" + key
				}
				locators[key] = name
			}
		}
	}
	locator := pullLocator(locators)
	stack := object{}
	for kind, keys := range map[string]string{
		"models":   "name enabled description type limits capabilities cost pricing effort connections",
		"agents":   "name enabled description instruction tools storages memory modes default_mode",
		"tools":    "name enabled description input_schema output_schema metadata_schema timeout_seconds visibility",
		"storages": "name enabled description",
	} {
		if obj(remote[kind]) == nil {
			return nil, invalid
		}
		group := object{}
		for slug, raw := range obj(remote[kind]) {
			if !nameRE.MatchString(slug) {
				return nil, invalid
			}
			s := fields(obj(raw), strings.Fields(keys)...)
			if kind == "agents" && obj(raw)["compaction"] != nil {
				s["compaction"] = fields(obj(obj(raw)["compaction"]), "model", "effort")
			}
			if _, ok := s["enabled"].(bool); !ok {
				return nil, invalid
			}
			if kind == "models" {
				var connections []any
				for _, item := range list(s["connections"]) {
					n := exportedConnection(obj(item))
					switch obj(n["credentials"])["mode"] {
					case "api_key":
						n["credentials"] = object{"api_key": object{"var": locator("model", slug, str(n["slug"]), "key")}}
					case "none":
						n["credentials"] = object{"none": object{}}
					default:
						return nil, invalid
					}
					connections = append(connections, n)
				}
				s["connections"] = connections
			}
			group[slug] = s
		}
		stack[kind] = group
	}
	if v, ok := remote["access"]; ok {
		if obj(v) == nil {
			return nil, invalid
		}
		stack["access"] = fields(obj(v), "plans", "quotas", "default_plan")
	}
	settings := object{}
	if v, ok := remote["app"]; ok {
		if obj(v) == nil {
			return nil, invalid
		}
		settings = fields(obj(v), "transcription", "tool_endpoint", "event_endpoint")
		if obj(v)["compaction"] != nil {
			settings["compaction"] = fields(obj(obj(v)["compaction"]), "model", "effort")
		}
	}
	for _, key := range []string{"tool_endpoint", "event_endpoint"} {
		prior, configured := obj(local["app"])[key]
		if hidden {
			delete(settings, key)
			if configured {
				settings[key] = prior
			}
		} else if dest := obj(settings[key]); dest != nil && (dest["url_source"] == "env" || obj(prior)["var"] != nil) {
			settings[key] = fields(dest, "events")
			name := str(obj(prior)["var"])
			if name == "" {
				name = map[string]string{"tool_endpoint": "AIMOUNT_TOOL_URL", "event_endpoint": "AIMOUNT_EVENT_URL"}[key]
			}
			obj(settings[key])["var"] = name
		}
	}
	if len(settings) > 0 {
		stack["app"] = settings
	}
	if err := caught(func() { validateEnvironment(stack) }); err != nil {
		return nil, invalid
	}
	return stack, nil
}

func (r *runner) pullEnvironment(c *Client, o Options, target, team object) ([]string, bool, error) {
	app, env := str(obj(target["app"])["id"]), obj(target["environment"])
	selected, prefix := "", ""
	if _, err := os.Lstat(filepath.Join(o.Root, "environments")); !os.IsNotExist(err) || team["environments"] != nil {
		selected = str(env["slug"])
		prefix = "environments/" + selected + "/"
	}
	before := map[string]pullEntry{}
	local, config, err := readEnvironment(r.ctx, o.Root, selected, before)
	if err != nil {
		return nil, false, err
	}
	changed := commandError("local_changed", "Local Stack changed during pull; retry explicitly", 2)
	if wire(team) != wire(config) {
		return nil, false, changed
	}
	var parent object
	if selected != "" {
		ancestor := str(obj(obj(config["environments"])[selected])["extends"])
		parent, _, err = readEnvironment(r.ctx, o.Root, ancestor, map[string]pullEntry{})
		if err != nil {
			return nil, false, err
		}
	}
	writable := func(name string) bool {
		return strings.HasPrefix(name, prefix) && environmentPullPath(strings.Split(strings.TrimPrefix(name, prefix), "/"))
	}
	managed := maps.Clone(before)
	maps.DeleteFunc(managed, func(name string, _ pullEntry) bool { return !writable(name) })
	path := managementBase + "apps/" + app + "/environments/" + str(env["id"]) + "/stack"
	response, err := c.request(r.ctx, "GET", path, "", "")
	if err != nil {
		return nil, false, err
	}
	hidden, ok := response["endpoints_hidden"].(bool)
	if !ok || response["app_id"] != app || response["environment_id"] != env["id"] || !numberIs(response["version"], 1) {
		return nil, false, &APIError{Status: 200, Code: "invalid_response"}
	}
	if hidden {
		fmt.Fprintln(r.errOut, "Warning: "+hiddenEndpoints)
	}
	stack, err := portableStack(obj(response["graph"]), local, hidden)
	if err != nil {
		return nil, hidden, err
	}
	if parent != nil && !hidden && env["type"] != "personal" {
		for _, key := range []string{"tool_endpoint", "event_endpoint"} {
			if obj(parent["app"])[key] != nil && obj(stack["app"])[key] == nil {
				if stack["app"] == nil {
					stack["app"] = object{}
				}
				obj(stack["app"])[key] = nil
			}
		}
	}
	for _, key := range []string{"transcription", "compaction"} {
		if obj(parent["app"])[key] != nil && obj(stack["app"])[key] == nil {
			if stack["app"] == nil {
				stack["app"] = object{}
			}
			obj(stack["app"])[key] = nil
		}
	}
	files := layerFiles(parent, stack, prefix)
	if err := r.reviewPull(o, managed, files); err != nil {
		return nil, hidden, err
	}
	validate := func(stage string) error {
		if selected != "" {
			// Validate the composed graph, not the overrides in isolation.
			for name := range before {
				if writable(name) {
					continue
				}
				if err := managedPath(o.Root, name); err != nil {
					return err
				}
				data, err := os.ReadFile(filepath.Join(o.Root, name))
				if err != nil || pullHash(data) != before[name].Before {
					return changed
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(stage, name)), 0700); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(stage, name), data, 0600); err != nil {
					return err
				}
			}
			if config != nil {
				if err := os.WriteFile(filepath.Join(stage, "aimount.yaml"), []byte(yamlString(config)), 0600); err != nil {
					return err
				}
			}
		}
		built, _, err := readEnvironment(r.ctx, stage, selected, map[string]pullEntry{})
		if err != nil {
			return err
		}
		if wire(built) != wire(stack) {
			return commandError("pull_mismatch", "Rebuilt files do not match the saved Stack", 2)
		}
		return nil
	}
	snapshot := func(ctx context.Context, root string) (map[string]pullEntry, error) {
		fresh := map[string]pullEntry{}
		_, next, err := readEnvironment(ctx, root, selected, fresh)
		if err != nil || !maps.Equal(before, fresh) || wire(next) != wire(config) {
			return nil, changed
		}
		return managed, nil
	}
	journal, err := preparePublication(r.ctx, o.Root, files, managed, validate, snapshot)
	if err != nil {
		return nil, hidden, err
	}
	if err := publishPull(r.ctx, o.Root, journal); err != nil {
		return nil, hidden, err
	}
	return slices.Sorted(maps.Keys(files)), hidden, nil
}
