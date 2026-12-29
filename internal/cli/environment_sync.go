package cli

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

func (o Options) stackCommand() bool {
	return o.Command == "pull" || o.Command == "plan" || o.Command == "apply"
}

func writeEnvironmentPlan(w io.Writer, plan object) {
	fmt.Fprintln(w, "App", plan["app_id"], "Environment", plan["environment_id"])
	for _, v := range objects(plan["changes"]) {
		fmt.Fprint(w, strings.ToUpper(str(v["operation"])), " ", v["kind"], " ", v["slug"])
		if n := v["previous_revision"]; n != nil {
			fmt.Fprint(w, " (revision ", n, ")")
		}
		fmt.Fprintln(w)
		if v["operation"] == "delete" {
			fmt.Fprintln(w, "      Deletion is irreversible. History will be erased; queued work cannot use a replacement.")
			continue
		}
		writeResourceDiff(w, v)
		if impact := obj(v["impact"]); impact != nil {
			for _, field := range []struct{ key, label string }{{"agents", "Affected Agents"}, {"plans", "Affected Plans"}, {"lost_defaults", "Lost defaults"}} {
				if names := list(impact[field.key]); len(names) > 0 {
					fmt.Fprintln(w, "      "+field.label+":", names)
				}
			}
			if impact["transcription"] == true {
				fmt.Fprintln(w, "      Dictation uses this Model.")
			}
		}
	}
	if plan["changed"] == false {
		fmt.Fprintln(w, "No changes.")
	}
	for _, v := range list(plan["retained"]) {
		fmt.Fprintln(w, "RETAIN", v)
	}
	if plan["endpoints_hidden"] == true {
		fmt.Fprintln(w, hiddenEndpoints)
	}
	if impact := obj(obj(plan["read_set"])["access_impact"]); impact != nil {
		fmt.Fprintln(w, "Affected users:", impact["affected_users"])
		if len(list(impact["retired_quotas"])) > 0 {
			fmt.Fprintln(w, "Retire old Quota periods:", impact["retired_quotas"])
			fmt.Fprintln(w, "Close active balances:", impact["closing_balances"])
			fmt.Fprintln(w, "Cancel pending Grants:", impact["cancelled_pending_grants"])
		}
		if len(list(impact["removed_plans"])) > 0 {
			fmt.Fprintln(w, "Clear explicit user assignments:", impact["reassigned_users"])
			fallback := str(impact["fallback_plan"])
			if fallback == "" {
				fallback = "baseline access (no Plan)"
			}
			fmt.Fprintln(w, "Remove Plans:", impact["removed_plans"], "— assignments will revert to", fallback)
		}
		if len(list(impact["removed_quotas"])) > 0 {
			fmt.Fprintln(w, "Remove Quotas:", impact["removed_quotas"], "— these limits will no longer apply")
		}
	}
	for _, item := range objects(obj(plan["read_set"])["credentials"]) {
		fmt.Fprint(w, "KEY ", item["action"], " ", item["slug"], " ", item["target"])
		if item["destination"] != nil {
			fmt.Fprint(w, " ", textValue(str(item["previous_destination"])), " → ", textValue(str(item["destination"])))
		}
		if item["var"] != nil {
			fmt.Fprint(w, " ", item["var"])
		}
		fmt.Fprintln(w)
	}
}

func stackResponse(raw object, app, env string, planning bool) (object, error) {
	invalid := &APIError{Status: 200, Code: "invalid_response", Unknown: !planning}
	if raw["app_id"] != app || raw["environment_id"] != env || list(raw["changes"]) == nil || list(raw["retained"]) == nil || raw["changed"] != (len(list(raw["changes"])) > 0) {
		return nil, invalid
	}
	if _, ok := raw["endpoints_hidden"].(bool); !ok {
		return nil, invalid
	}
	result := fields(raw, "app_id", "environment_id", "changed", "endpoints_hidden", "retained", "state")
	for _, k := range list(result["retained"]) {
		if slug, ok := strings.CutPrefix(str(k), "storage/"); ok && nameRE.MatchString(slug) {
			continue
		}
		if !slices.Contains([]string{"access", "event_endpoint", "tool_endpoint", "transcription", "compaction"}, str(k)) {
			return nil, invalid
		}
	}
	changes := []any{}
	for _, v := range objects(raw["changes"]) {
		kind := str(v["kind"])
		singleton := kind == "access" || kind == "integration" || kind == "transcription" || kind == "compaction"
		if !slices.Contains([]string{"agent", "model", "tool", "access", "integration", "storage", "transcription", "compaction"}, kind) || !slices.Contains([]string{"create", "update", "delete"}, str(v["operation"])) || !singleton && !nameRE.MatchString(str(v["slug"])) {
			return nil, invalid
		}
		if singleton && v["slug"] != "" {
			return nil, invalid
		}
		change := fields(v, "kind", "slug", "operation")
		for _, key := range []string{"revision", "previous_revision"} {
			if n, ok := v[key]; ok {
				if _, valid := exactInt(n, 1<<63-1, 1); !valid {
					return nil, invalid
				}
				change[key] = n
			}
		}
		if planning {
			if raw, ok := v["impact"]; ok {
				impact := obj(raw)
				if _, ok := impact["transcription"].(bool); !ok || kind != "model" {
					return nil, invalid
				}
				for _, key := range []string{"agents", "plans", "lost_defaults"} {
					if list(impact[key]) == nil {
						return nil, invalid
					}
					for _, val := range list(impact[key]) {
						parts := strings.Split(str(val), "/")
						if key == "lost_defaults" && (len(parts) < 2 || len(parts) > 3) || key != "lost_defaults" && len(parts) != 1 {
							return nil, invalid
						}
						for _, part := range parts {
							if !nameRE.MatchString(part) {
								return nil, invalid
							}
						}
					}
				}
				change["impact"] = fields(impact, "agents", "plans", "lost_defaults", "transcription")
			}
			for _, side := range []string{"before", "after"} {
				if raw, ok := v[side]; ok {
					if raw == nil && (kind == "compaction" || kind == "transcription") {
						change[side] = nil
						continue
					}
					if obj(raw) == nil {
						return nil, invalid
					}
					change[side] = reviewConfiguration(kind, obj(raw))
				}
			}
		}
		changes = append(changes, change)
	}
	result["changes"] = changes
	if !planning {
		return result, nil
	}
	if empty, ok := raw["empty"].(bool); ok {
		result["empty"] = empty
	}
	rs := obj(raw["read_set"])
	if rs["environment_id"] != env || list(rs["resources"]) == nil || list(rs["credentials"]) == nil || str(rs["membership_incarnation"]) == "" || len(str(rs["graph_digest"])) != 64 {
		return nil, invalid
	}
	read := fields(rs, "environment_id", "membership_incarnation", "membership_version", "membership_access_epoch", "app_lifecycle_epoch", "graph_digest")
	for _, name := range []string{"membership_version", "membership_access_epoch", "app_lifecycle_epoch"} {
		if _, ok := exactInt(read[name], 1<<63-1, 0); !ok {
			return nil, invalid
		}
	}
	resources, creds := []any{}, []any{}
	for _, v := range objects(rs["resources"]) {
		prefix := map[string]string{"agent": "agt", "model": "mdl", "tool": "tol", "storage": "sto", "access": "env", "integration": "env", "transcription": "env", "compaction": "env"}[str(v["kind"])]
		if prefix == "" || !idValid(str(v["id"]), prefix) || str(v["etag"]) == "" || prefix == "env" && (v["id"] != env || v["slug"] != "") || prefix != "env" && !nameRE.MatchString(str(v["slug"])) {
			return nil, invalid
		}
		resources = append(resources, fields(v, "kind", "slug", "id", "etag"))
	}
	for _, v := range objects(rs["credentials"]) {
		if !nameRE.MatchString(str(v["slug"])) || !nameRE.MatchString(str(v["target"])) || v["id"] != "" && !idValid(str(v["id"]), "mdl") || !slices.Contains([]string{"retain", "remove", "replace", "clear", "unconfigured"}, str(v["action"])) {
			return nil, invalid
		}
		if _, ok := exactInt(v["expected_version"], maxSafe, 0); !ok {
			return nil, invalid
		}
		if v["action"] == "replace" && (str(v["destination"]) == "" || len(str(v["destination_digest"])) != 64) {
			return nil, invalid
		}
		creds = append(creds, fields(v, "slug", "id", "target", "action", "expected_version", "destination_digest", "previous_destination", "destination"))
	}
	if raw, ok := rs["access_impact"]; ok {
		impact := obj(raw)
		for _, key := range []string{"affected_users", "reassigned_users", "closing_balances", "cancelled_pending_grants"} {
			if _, ok := exactInt(impact[key], 1<<63-1, 0); !ok {
				return nil, invalid
			}
		}
		if impact["fallback_plan"] != "" && !nameRE.MatchString(str(impact["fallback_plan"])) {
			return nil, invalid
		}
		for _, key := range []string{"removed_plans", "removed_quotas", "retired_quotas"} {
			if list(impact[key]) == nil {
				return nil, invalid
			}
			for _, slug := range list(impact[key]) {
				if !nameRE.MatchString(str(slug)) {
					return nil, invalid
				}
			}
		}
		read["access_impact"] = fields(impact, "removed_plans", "removed_quotas", "affected_users", "fallback_plan", "retired_quotas", "reassigned_users", "closing_balances", "cancelled_pending_grants")
	}
	read["resources"], read["credentials"] = resources, creds
	result["read_set"] = read
	return result, nil
}

func removesAccess(read object) bool {
	impact := obj(read["access_impact"])
	return len(list(impact["removed_plans"]))+len(list(impact["removed_quotas"])) > 0
}

func bindStackInputs(graph object) map[string]stackInput {
	inputs := map[string]stackInput{}
	for slug, v := range obj(graph["models"]) {
		for _, n := range objects(obj(v)["connections"]) {
			name := str(n["slug"])
			mode := "none"
			if key := obj(obj(n["credentials"])["api_key"]); key != nil {
				mode = "api_key"
				inputs[slug+"/"+name] = stackInput{connection: n, locator: str(key["var"]), parent: object{"slug": slug}, target: name}
			}
			n["credentials"] = object{"mode": mode}
		}
	}
	return inputs
}

func (r *runner) syncStack(c *Client, o Options, app, env string, graph object, implicitCustom bool) (object, error) {
	path := managementBase + "apps/" + app + "/environments/" + env + "/stack/"
	inputs := bindStackInputs(graph)
	for _, k := range []string{"tool_endpoint", "event_endpoint"} {
		dest := obj(obj(graph["app"])[k])
		if dest == nil {
			continue
		}
		if k == "event_endpoint" && dest["events"] == nil {
			dest["events"] = []any{"run.completed", "run.failed", "run.cancelled"}
		}
		if name := str(dest["var"]); name != "" {
			delete(dest, "var")
			dest["url_source"] = "env"
			if value, ok := r.env[name]; ok {
				if implicitCustom {
					return nil, explicitAPIRequired()
				}
				if err := caught(func() { stackEndpoint(value, name) }); err != nil {
					return nil, commandError("invalid_endpoint", "Check webhook variable "+name, 1)
				}
				dest["url"] = value
			}
		}
	}
	input := object{"graph": graph, "prune": o.Prune || o.Command == "plan"}
	body := wire(input)
	if len(body) > 16<<20 {
		return nil, commandError("payload_too_large", "Stack exceeds 16 MiB", 1)
	}
	raw, err := c.request(r.ctx, "POST", path+"plan", body, "")
	if err != nil {
		return nil, err
	}
	plan, err := stackResponse(raw, app, env, true)
	if err != nil {
		return nil, err
	}
	read := obj(plan["read_set"])
	for _, v := range objects(plan["changes"]) {
		if v["operation"] == "delete" && (!o.Prune && o.Command != "plan" || v["kind"] == "storage") {
			return nil, commandError("stack_prune_required", "Review resource deletions with aimount plan and approve with apply --prune. Storage cannot be deleted by Stack.", 1)
		}
	}
	var needed []stackInput
	changedOrigin := false
	for _, cred := range objects(read["credentials"]) {
		if cred["action"] == "clear" || cred["action"] == "unconfigured" {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		if cred["action"] != "replace" {
			continue
		}
		k := str(cred["slug"]) + "/" + str(cred["target"])
		n, ok := inputs[k]
		if !ok {
			return nil, commandError("invalid_response", "Unexpected provider key request", 1)
		}
		delete(inputs, k)
		cred["var"] = n.locator
		needed = append(needed, n)
		changedOrigin = changedOrigin || str(cred["previous_destination"]) != ""
	}
	if o.Command == "plan" {
		return plan, nil
	}
	if o.WatchState != "" {
		if plan["state"] != o.WatchState {
			return nil, commandError("stack_read_set_conflict", "Console changed the saved configuration. Review differences before restarting dev.", 2)
		}
		if len(list(read["credentials"])) > 0 {
			return nil, commandError("confirmation_required", "Credential changes require separate review. Restart dev.", 3)
		}
		for _, v := range objects(plan["changes"]) {
			if v["kind"] == "access" || v["operation"] == "delete" {
				return nil, commandError("confirmation_required", "Sensitive changes require separate review. Restart dev.", 3)
			}
		}
		o.Yes = true
		o.NonInteractive = true
	}
	if o.Output != "json" {
		writeEnvironmentPlan(r.errOut, plan)
	}
	if o.RequireEmpty && (plan["empty"] != true || plan["endpoints_hidden"] != false || slices.ContainsFunc(objects(read["resources"]), func(v object) bool { return v["id"] != env })) {
		return nil, commandError("not_empty", "Target Environment is not empty", 2)
	}
	if plan["changed"] == false {
		return plan, nil
	}
	if len(needed) > 0 && implicitCustom {
		return nil, explicitAPIRequired()
	}
	if err := r.confirm("Apply these changes?", o, o.Yes); err != nil {
		return nil, err
	}
	if changedOrigin {
		if o.NonInteractive && !o.AllowKeyDestinationChange {
			return nil, commandError("key_destination_change", "Review both destinations with aimount plan and supply --allow-key-destination-change separately", 3)
		}
		if err := r.confirm("Send replacement provider keys to the changed destinations?", o, o.AllowKeyDestinationChange); err != nil {
			return nil, err
		}
		input["allow_key_destination_change"] = true
	}
	if removesAccess(read) {
		if o.NonInteractive && !o.AllowAccessRemoval {
			return nil, commandError("access_removal_required", "Review the affected users with aimount plan and supply --allow-access-removal separately", 3)
		}
		if err := r.confirm("Remove these Plans or Quotas and change access for the affected users?", o, o.AllowAccessRemoval); err != nil {
			return nil, err
		}
		input["allow_access_removal"] = true
	}
	if len(needed) > 0 {
		values, err := r.stackValues(needed, o, c.token)
		if err != nil {
			return nil, err
		}
		input["credentials"] = values
	}
	for _, v := range objects(read["credentials"]) {
		delete(v, "var")
	}
	input["read_set"] = read
	return r.applyReviewed(c, o, path, app, env, wire(input))
}

func (r *runner) applyReviewed(c *Client, o Options, path, app, env, body string) (object, error) {
	if len(body) > 16<<20 {
		return nil, commandError("payload_too_large", "Stack with supplied credentials exceeds 16 MiB", 1)
	}
	ms, err := c.serverTime()
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("s1.%d.%s", ms, uuid())
	for {
		ack, err := c.request(r.ctx, "POST", path+"apply", body, key)
		if err == nil {
			return stackResponse(ack, app, env, false)
		}
		problem, ok := err.(*APIError)
		if !ok || !problem.Unknown || o.NonInteractive {
			return nil, err
		}
		if err := r.confirmRetry(o, problem); err != nil {
			return nil, err
		}
	}
}

func (r *runner) stackValues(needed []stackInput, o Options, token string) (map[string]object, error) {
	if err := checkRequired(needed, r.env, o.NonInteractive); err != nil {
		return nil, err
	}
	if err := r.fillSecrets(needed, o, token); err != nil {
		return nil, err
	}
	values := map[string]object{}
	for _, n := range needed {
		slug := str(n.parent["slug"])
		if values[slug] == nil {
			values[slug] = object{}
		}
		values[slug][n.target] = objects(n.parent["credential_changes"])[0]["value"]
	}
	return values, nil
}
