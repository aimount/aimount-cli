package cli

import (
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
)

func mergeName(d object) string {
	if d["kind"] == "access" || d["kind"] == "transcription" || d["kind"] == "compaction" {
		return str(d["kind"])
	}
	return str(d["kind"]) + "/" + str(d["slug"])
}

func missingStorage(d object) bool {
	return d["kind"] == "storage" && (d["decision"] == "delete" || d["decision"] == "conflict" && d["source_missing"] == true)
}

func writeComparison(out io.Writer, diff object) {
	fmt.Fprintln(out, "App", diff["app_id"], diff["source_environment_id"], "→", diff["environment_id"])
	for _, d := range objects(diff["differences"]) {
		local := ""
		if d["local"] == true {
			local = " (Local, excluded by default)"
		}
		if missingStorage(d) {
			fmt.Fprintln(out, "RETAIN", mergeName(d)+local, "(delete separately in the target)")
		} else {
			fmt.Fprintln(out, strings.ToUpper(str(d["decision"])), mergeName(d)+local)
		}
	}
}

func mergeSelections(o Options, diffs []object) ([]any, error) {
	requested := map[string]string{}
	for resolution, names := range map[string][]string{"source": o.Take, "target": o.Keep} {
		for _, name := range names {
			if name == "" || requested[name] != "" {
				return nil, commandError("invalid_selection", "Choose each resource only once", 1)
			}
			requested[name] = resolution
		}
	}
	explicit := len(requested) > 0
	if o.IncludeLocal && !explicit {
		return nil, commandError("invalid_selection", "Choose Local resources explicitly with --take or --keep", 1)
	}
	var selections []any
	for _, d := range diffs {
		name := mergeName(d)
		resolution := requested[name]
		if explicit && resolution == "" {
			continue
		}
		if d["local"] == true && (!explicit || !o.IncludeLocal) {
			continue
		}
		if missingStorage(d) && resolution != "target" {
			if explicit {
				return nil, commandError("invalid_selection", "Merge cannot delete "+name+". Delete it separately in the target.", 1)
			}
			continue
		}
		if resolution == "" {
			switch d["decision"] {
			case "conflict":
				return nil, commandError("merge_conflict", "Resolve "+name+" with --take or --keep, or select other resources explicitly", 2)
			case "add", "update", "delete":
				resolution = "source"
			default:
				continue
			}
		}
		if d["decision"] == "keep" || d["decision"] == "accepted" || resolution == "target" && d["decision"] != "conflict" {
			return nil, commandError("invalid_selection", "Select an actionable change or keep a conflict", 1)
		}
		delete(requested, name)
		choice := fields(d, "kind", "slug")
		choice["resolution"] = resolution
		if d["local"] == true {
			choice["include_local"] = true
		}
		selections = append(selections, choice)
	}
	if len(requested) > 0 {
		return nil, commandError("invalid_selection", "Check resource names with env diff. Local resources also require --include-local.", 1)
	}
	return selections, nil
}

func (r *runner) mergeEnvironment(c *Client, o Options, target object) (object, error) {
	app, env := str(obj(target["app"])["id"]), str(obj(target["environment"])["id"])
	source, err := c.resolveEnvironment(r.ctx, app, o.Args[1])
	if err != nil {
		return nil, err
	}
	if source["id"] == env {
		return nil, commandError("same_environment", "Choose a different destination", 1)
	}
	path := managementBase + "apps/" + app + "/environments/" + env + "/merge/"
	input := object{"source_environment_id": source["id"]}
	raw, err := c.request(r.ctx, "POST", path+"plan", wire(input), "")
	if err != nil {
		return nil, err
	}
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	comparison, err := hex.DecodeString(str(raw["comparison"]))
	if err != nil || len(comparison) != 32 || raw["app_id"] != app || raw["environment_id"] != env || list(raw["differences"]) == nil {
		return nil, invalid
	}
	seen := map[string]bool{}
	diffs := []any{}
	for _, value := range list(raw["differences"]) {
		d := obj(value)
		kind := str(d["kind"])
		singleton := kind == "access" || kind == "transcription" || kind == "compaction"
		if _, ok := d["local"].(bool); !ok || !slices.Contains([]string{"agent", "model", "tool", "access", "storage", "transcription", "compaction"}, kind) || singleton && d["slug"] != "" || !singleton && !nameRE.MatchString(str(d["slug"])) || seen[mergeName(d)] || !slices.Contains([]string{"same", "add", "update", "delete", "keep", "accepted", "conflict"}, str(d["decision"])) {
			return nil, invalid
		}
		seen[mergeName(d)] = true
		if _, present := d["source_missing"]; present {
			if _, ok := d["source_missing"].(bool); !ok {
				return nil, invalid
			}
		}
		diffs = append(diffs, fields(d, "kind", "slug", "local", "decision", "source_missing"))
	}
	diff := object{"app_id": app, "environment_id": env, "source_environment_id": source["id"], "differences": diffs, "comparison": raw["comparison"]}
	if o.Args[0] == "diff" {
		return diff, nil
	}
	if o.Output != "json" {
		writeComparison(r.errOut, diff)
	}
	selection, err := mergeSelections(o, objects(diffs))
	if err != nil {
		return nil, err
	}
	if len(selection) == 0 {
		diff["changed"] = false
		return diff, nil
	}
	input["selections"], input["comparison"] = selection, raw["comparison"]
	raw, err = c.request(r.ctx, "POST", path+"plan", wire(input), "")
	if err != nil {
		return nil, err
	}
	if raw["comparison"] != input["comparison"] {
		return nil, invalid
	}
	plan, err := stackResponse(raw, app, env, true)
	if err != nil {
		return nil, err
	}
	if o.Output != "json" {
		for _, item := range objects(selection) {
			fmt.Fprintln(r.errOut, "Accept", item["resolution"], "for", mergeName(item))
		}
		writeEnvironmentPlan(r.errOut, plan)
	}
	read := obj(plan["read_set"])
	input["read_set"] = read
	if err := r.confirm("Merge these selections and record the accepted versions?", o, o.Yes); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(objects(plan["changes"]), func(c object) bool { return c["operation"] == "delete" }) {
		if err := r.confirm("Permanently delete the reviewed resources? (--allow-delete)", o, o.AllowDelete); err != nil {
			return nil, err
		}
		input["allow_delete"] = true
	}
	if removesAccess(read) {
		if err := r.confirm("Remove the reviewed Plans or Quotas? (--allow-access-removal)", o, o.AllowAccessRemoval); err != nil {
			return nil, err
		}
		input["allow_access_removal"] = true
	}
	var missing []any
	for _, cred := range objects(read["credentials"]) {
		switch cred["action"] {
		case "replace":
			return nil, invalid
		case "clear", "unconfigured":
			missing = append(missing, fields(cred, "slug", "target"))
		}
		if cred["action"] == "clear" && input["allow_key_destination_change"] == nil {
			if err := r.confirm("Clear the affected provider keys? (--allow-key-destination-change)", o, o.AllowKeyDestinationChange); err != nil {
				return nil, err
			}
			input["allow_key_destination_change"] = true
		}
	}
	result, err := r.applyReviewed(c, o, path, app, env, wire(input))
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		result["unconfigured"] = missing
	}
	return result, nil
}
