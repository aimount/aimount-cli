package cli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

var resourceNames = map[string]string{"model": "Model", "tool": "Tool", "agent": "Agent", "app": "App"}

func planSummary(plan object) string {
	counts := map[string]int{}
	var warnings []string
	for _, c := range objects(plan["changes"]) {
		op := str(c["operation"])
		counts[op]++
		if op != "DELETE" {
			continue
		}
		scope := map[string]string{
			"app":   "App-owned Users/conversations/Files/configuration erasure (physical cleanup asynchronous; shared Agents/Models/Tools preserved)",
			"agent": "Agent-owned configuration erasure (physical cleanup asynchronous; ordinary conversation history preserved)",
			"tool":  "removal of the Tool and its contracts",
			"model": "removal of the Model, its Connections and saved provider API keys",
		}
		kind := str(c["kind"])
		warnings = append(warnings, fmt.Sprintf("  ! Delete %s %s: IRREVERSIBLE %s.\n", resourceNames[kind], textValue(str(c["slug"])), scope[kind]))
	}
	if len(counts) == 0 {
		return "  ✓ No changes. Your Stack is up to date.\n"
	}
	summary := fmt.Sprintf("  Plan: %d to create, %d to update, %d to delete", counts["CREATE"], counts["UPDATE"], counts["DELETE"])
	for _, op := range slices.Sorted(maps.Keys(counts)) {
		switch op {
		case "CREATE", "UPDATE", "DELETE":
			continue
		}
		summary += fmt.Sprintf(", %d to %s", counts[op], strings.ToLower(textValue(op)))
	}
	slices.Sort(warnings)
	if resets := objects(plan["quota_resets"]); len(resets) > 0 {
		warnings = append(warnings, "  ! Quota retirement: current usage and outstanding Grants do not transfer. History and in-flight settlement stay with the original period.\n")
		for _, reset := range resets {
			line := str(reset["app"]) + "/" + str(reset["key"]) + ": " + str(reset["reason"])
			if before, after := str(reset["before"]), str(reset["after"]); before != "" || after != "" {
				line += " (" + before + " → " + after + ")"
			}
			warnings = append(warnings, "    "+textValue(line)+"\n")
		}
	}
	return summary + ".\n" + strings.Join(warnings, "")
}

func appliedSummary(resources []object) string {
	counts := map[string]int{}
	for _, r := range resources {
		if r["changed"] == true {
			op := str(r["operation"])
			if op == "CREDENTIAL" {
				op = "ROTATE"
			}
			counts[op]++
		}
	}
	var parts []string
	for _, op := range []string{"CREATE", "UPDATE", "DELETE", "ARCHIVE", "RESTORE", "ROTATE"} {
		if counts[op] > 0 {
			parts = append(parts, fmt.Sprintf("%d %sd", counts[op], strings.ToLower(op)))
			delete(counts, op)
		}
	}
	for _, op := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%d %s", counts[op], textValue(op)))
	}
	return strings.Join(parts, " · ")
}

func semantic(plan object, verbose bool) string {
	changes := objects(plan["changes"])
	slices.SortFunc(changes, func(a, b object) int {
		return cmp.Or(strings.Compare(str(a["slug"]), str(b["slug"])), strings.Compare(str(a["operation"]), str(b["operation"])))
	})
	r := review{verbose: verbose}
	for _, kind := range []string{"model", "tool", "agent", "app"} {
		first := true
		for _, change := range changes {
			if change["kind"] != kind {
				continue
			}
			if first {
				fmt.Fprintf(&r, "\n  %ss\n", resourceNames[kind])
				first = false
			}
			r.resource(change)
		}
	}
	if needed := objects(plan["required_secrets"]); len(needed) > 0 {
		r.WriteString("\n  Required secrets:\n")
		for _, item := range needed {
			fmt.Fprintln(&r, "  "+textValue(fmt.Sprintf("%s (%s) → %s/%s [%s, %s]", item["var"], item["source"], item["model"], item["connection"], item["provider"], item["origin"])))
		}
	}
	r.WriteString(webhookNotices(plan))
	r.WriteString("\n" + planSummary(plan))
	return r.String()
}

func webhookNotices(plan object) string {
	var r strings.Builder
	variables := map[string]string{}
	for _, input := range objects(plan["optional_inputs"]) {
		variables[str(input["app"])] = " (" + textValue(str(input["var"])) + ")"
	}
	for _, app := range list(plan["missing_tool_endpoints"]) {
		fmt.Fprintf(&r, "  Optional webhook not configured for %s%s; server Tool calls are unavailable.\n", textValue(str(app)), variables[str(app)])
	}
	return r.String()
}

type review struct {
	strings.Builder
	verbose bool
}

func (r *review) line(message string) {
	fmt.Fprintln(r, "      "+textValue(message))
}

func (r *review) field(label, before, after string) {
	if before == after {
		return
	}
	if before != "" {
		after = before + " → " + cmp.Or(after, "none")
	}
	r.line(label + ": " + after)
}

func (r *review) description(label string, before, after object) {
	a, b := str(before["description"]), str(after["description"])
	if !r.verbose && (len(a)+len(b) > 120 || strings.ContainsAny(a+b, "\r\n")) {
		if a != b && before != nil {
			r.line(label + " changed")
		}
		return
	}
	if before != nil || r.verbose {
		r.field(label, a, b)
	}
}

func (r *review) resource(c object) {
	before, after := obj(c["before"]), obj(c["after"])
	slug, op := str(c["slug"]), str(c["operation"])
	name := cmp.Or(str(after["name"]), str(c["display_name"]), str(before["name"]))
	label := slug
	if name != "" && name != slug {
		label += "  " + name
	}
	if r.verbose && str(c["id"]) != "" {
		label += " [" + str(c["id"]) + "]"
	}
	mark := "~"
	switch op {
	case "CREATE":
		mark = "+"
		if c["archived"] == true {
			label += " [archived]"
		}
	case "DELETE":
		mark = "-"
	case "UPDATE":
	default:
		label += " (" + strings.ToLower(op) + ")"
	}
	fmt.Fprintf(r, "  %s %s\n", mark, textValue(label))
	if c["kind"] == "tool" {
		r.tool(c, before, after)
	}
	if op == "CREATE" || op == "UPDATE" {
		if before != nil {
			r.field("Name", str(before["name"]), str(after["name"]))
		}
		r.description("Description", before, after)
		switch c["kind"] {
		case "model":
			r.model(before, after)
		case "agent":
			r.set("Tools", references(before["tools"]), references(after["tools"]), before != nil)
			old, next := str(before["instruction"]), str(after["instruction"])
			if old != next && (before != nil || r.verbose) {
				fmt.Fprintln(r, "      "+instructionDiff(old, next, r.verbose))
			}
		case "app":
			r.app(before, after)
			if c["env_endpoint_changed"] == true {
				r.line("Webhook URL: effective env-backed address changed (addresses redacted)")
			}
		}
	}
	for _, key := range objects(c["credential_review"]) {
		if !r.verbose && op == "CREATE" && key["action"] == "replace" && numberIs(key["expected_version"], 0) {
			continue // New keys are listed under Required secrets with their source and destination.
		}
		r.line(fmt.Sprintf("Provider API key: %s %s/%s (expected version %v)", key["action"], slug, key["target"], key["expected_version"]))
	}
}

func reviewKeys(a, b object) []string {
	keys := object{}
	maps.Copy(keys, a)
	maps.Copy(keys, b)
	return slices.Sorted(maps.Keys(keys))
}

func indexedMembers(items any, field string) object {
	out := object{}
	for _, item := range objects(items) {
		out[str(item[field])] = item
	}
	return out
}

func references(items any) []string {
	var out []string
	for _, item := range list(items) {
		ref := obj(item)
		name := cmp.Or(str(item), str(ref["slug"]))
		if contract := str(ref["contract"]); contract != "" {
			name += "@" + contract
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// Compare sorted lists by value, including any repeated limit rules.
func (r *review) set(label string, left, right []string, updating bool) {
	if !updating {
		r.field(label, "", strings.Join(right, ", "))
		return
	}
	var changes []string
	for len(left)+len(right) > 0 {
		switch {
		case len(right) == 0 || len(left) > 0 && left[0] < right[0]:
			changes = append(changes, "-"+left[0])
			left = left[1:]
		case len(left) == 0 || right[0] < left[0]:
			changes = append(changes, "+"+right[0])
			right = right[1:]
		default:
			left, right = left[1:], right[1:]
		}
	}
	r.field(label, "", strings.Join(changes, ", "))
}

func memberLabel(kind, name string, left, right object, updating bool) string {
	label := kind + " " + name
	if right == nil {
		return "- " + label
	}
	if left == nil && updating {
		return "+ " + label
	}
	return label
}

func setting(item object, key, fallback string) string {
	if item == nil {
		return ""
	}
	if item[key] == nil {
		return fallback
	}
	return fmt.Sprint(item[key])
}

func enabledLabel(c object) string {
	if c == nil {
		return ""
	}
	if c["enabled"] == false {
		return "Disabled"
	}
	return "Enabled"
}

func (r *review) model(before, after object) {
	for _, field := range []struct{ key, name string }{{"context_window_tokens", "Context window (tokens)"}, {"max_output_tokens", "Max output (tokens)"}, {"min_output_tokens", "Min output (tokens)"}} {
		r.field(field.name, setting(obj(before["limits"]), field.key, ""), setting(obj(after["limits"]), field.key, ""))
	}
	r.schema("Cost", before["cost"], after["cost"])
	r.schema("Effort", before["effort"], after["effort"])
	for _, key := range modalityFields {
		a, b := references(obj(before["capabilities"])[key]), references(obj(after["capabilities"])[key])
		if before == nil && !r.verbose && slices.Equal(b, []string{"text"}) {
			continue
		}
		r.set(map[string]string{"input_modalities": "Input", "output_modalities": "Output"}[key], a, b, before != nil)
	}
	left, right := indexedMembers(before["connections"], "slug"), indexedMembers(after["connections"], "slug")
	for _, slug := range reviewKeys(left, right) {
		a, b := obj(left[slug]), obj(right[slug])
		if wire(a) == wire(b) {
			continue
		}
		label := memberLabel("Connection", slug, a, b, before != nil)
		compact := a == nil && b != nil && !r.verbose
		if compact {
			provider := map[string]string{"openai": "OpenAI", "openai_compatible": "OpenAI-compatible"}[str(b["provider"])]
			r.line(label + ": " + cmp.Or(provider, str(b["provider"])) + " · " + str(b["model"]))
		} else {
			r.line(label)
		}
		if b == nil {
			a, b = nil, a // Show what is being removed, not a series of transitions to null.
		}
		if a != nil || b["name"] != slug && (!compact || !strings.EqualFold(str(b["name"]), slug)) {
			r.field("  Name", str(a["name"]), str(b["name"]))
		}
		if !compact {
			r.field("  Provider", str(a["provider"]), str(b["provider"]))
			r.field("  Model", str(a["model"]), str(b["model"]))
		}
		if !compact || b["provider"] != "openai" {
			r.field("  Destination", reviewDestination(a), reviewDestination(b))
		}
		if !compact || b["enabled"] == false {
			r.field("  Status", enabledLabel(a), enabledLabel(b))
		}
		for _, field := range []struct{ key, label, fallback string }{
			{"api", "API", "provider default"}, {"route_weight", "Route weight", "1"},
			{"thinking", "Thinking", "provider default"}, {"output_token_parameter", "Output token parameter", "max_completion_tokens"},
		} {
			if a[field.key] == nil && b[field.key] == nil {
				continue
			}
			value := func(c object) string {
				if (field.key == "thinking" || field.key == "output_token_parameter") && c != nil && c["api"] != "chat_completions" {
					return "not applicable"
				}
				return setting(c, field.key, field.fallback)
			}
			if a != nil || r.verbose || value(b) != field.fallback {
				r.field("  "+field.label, value(a), value(b))
			}
		}
		mode := func(c object) string {
			if obj(c["credentials"])["mode"] == "api_key" {
				return "provider API key"
			}
			return str(obj(c["credentials"])["mode"])
		}
		r.field("  Authentication", mode(a), mode(b))
		r.schema("  Cost", a["cost"], b["cost"])
	}
}

func reviewDestination(c object) string {
	if c["provider"] == "openai" {
		return keyOrigin(c)
	}
	return reviewedURL(str(c["base_url"]))
}

func reviewedURL(s string) string {
	if s != "" && caught(func() { endpoint(s, "URL") }) != nil {
		return "(redacted)"
	}
	return s
}

func contractType(v any) string {
	switch v {
	case "server_webhook":
		return "Webhook"
	case "client":
		return "Client"
	}
	return ""
}

func (r *review) tool(c, before, after object) {
	left, right := indexedMembers(before["contracts"], "name"), indexedMembers(after["contracts"], "name")
	old, next := str(before["current_contract"]), cmp.Or(str(after["current_contract"]), str(c["current_contract"]))
	a, b := contractType(obj(left[old])["type"]), cmp.Or(contractType(obj(right[next])["type"]), contractType(c["contract_type"]))
	label := cmp.Or(b, a, "Contract") + " · " + cmp.Or(next, old, "unknown")
	if a != "" && b != "" && a != b {
		label = a + " · " + old + " → " + label
	} else if old != "" && next != "" && old != next {
		label = cmp.Or(b, a, "Contract") + " · " + old + " → " + next
	}
	r.line(label)
	if c["operation"] != "UPDATE" && c["operation"] != "CREATE" {
		return
	}
	if before != nil || after["enabled"] == false || r.verbose {
		r.field("Status", enabledLabel(before), enabledLabel(after))
	}
	for _, version := range reviewKeys(left, right) {
		a, b := obj(left[version]), obj(right[version])
		if wire(a) == wire(b) {
			continue
		}
		label := memberLabel("Contract", version, a, b, before != nil)
		if b == nil {
			r.line(label + " · " + contractType(a["type"]))
			continue
		}
		if version != next || before != nil || r.verbose {
			r.line(label + " · " + contractType(b["type"]))
		}
		if a != nil {
			r.field("  Type", contractType(a["type"]), contractType(b["type"]))
		}
		r.description("  Description", a, b)
		w1, w2 := obj(a["webhook"]), obj(b["webhook"])
		if a != nil || r.verbose || w2["invocation_name"] != nil {
			automatic := str(c["slug"]) + " (automatic)"
			r.field("  Invocation name", setting(w1, "invocation_name", automatic), setting(w2, "invocation_name", automatic))
		}
		if a != nil || r.verbose || w2 != nil && !numberIs(w2["timeout_seconds"], 10) {
			r.field("  Timeout (seconds)", setting(w1, "timeout_seconds", "10"), setting(w2, "timeout_seconds", "10"))
		}
		if a != nil || r.verbose {
			if a == nil {
				a = object{"input_schema": object{}, "output_schema": object{}}
			}
			r.schema("  Input schema", a["input_schema"], b["input_schema"])
			r.schema("  Output schema", a["output_schema"], b["output_schema"])
		}
	}
}

func (r *review) schema(label string, a, b any) {
	if wire(a) == wire(b) {
		return
	}
	if obj(a) != nil && obj(b) != nil {
		for _, key := range reviewKeys(obj(a), obj(b)) {
			path := label + " · " + key
			old, existed := obj(a)[key]
			next, remains := obj(b)[key]
			switch {
			case !existed:
				r.line("+ " + path + ": " + schemaValue(next))
			case !remains:
				r.line("- " + path + ": " + schemaValue(old))
			default:
				r.schema(path, old, next)
			}
		}
		return
	}
	r.field(label, schemaValue(a), schemaValue(b))
}

func schemaValue(v any) string {
	switch item := v.(type) {
	case nil:
		return "null"
	case object:
		parts := []string{}
		for _, key := range slices.Sorted(maps.Keys(item)) {
			parts = append(parts, key+": "+schemaValue(item[key]))
		}
		return "object (" + strings.Join(parts, "; ") + ")"
	case []any:
		parts := []string{}
		for _, v := range item {
			parts = append(parts, schemaValue(v))
		}
		return "list (" + strings.Join(parts, ", ") + ")"
	case string:
		return fmt.Sprintf("%q", item)
	default:
		return fmt.Sprint(v)
	}
}

func reviewDefault(explicit, inherited string, choices []string) string {
	name, _ := resolve(explicit, inherited, choices)
	if explicit == "" && name != "" {
		return name + " (automatic)"
	}
	return name
}

func appDefault(spec object, group, key string) string {
	return reviewDefault(str(spec[key]), "", slices.Sorted(maps.Keys(obj(spec[group]))))
}

func (r *review) compaction(prefix string, before, after object, fallback string) {
	if before["compaction"] == nil && after["compaction"] == nil {
		return
	}
	describe := func(parent object) string {
		if parent == nil {
			return ""
		}
		policy := obj(parent["compaction"])
		if policy == nil {
			return fallback
		}
		model, effort := "(ordinary Model)", "(default effort)"
		if policy["model"] != nil {
			model = "Model " + str(policy["model"])
		}
		if policy["effort"] != nil {
			effort = "effort " + str(policy["effort"])
		}
		return model + ", " + effort
	}
	r.field(prefix+"Compaction", describe(before), describe(after))
}

func (r *review) app(before, after object) {
	a, b := obj(before["tool_endpoint"]), obj(after["tool_endpoint"])
	webhook := func(source object) string {
		if source == nil {
			return ""
		}
		if source["url_source"] == "env" {
			return "environment"
		}
		if a["url_source"] == "env" || b["url_source"] == "env" {
			return "literal (redacted)"
		}
		return reviewedURL(str(source["url"]))
	}
	r.field("Webhook URL", webhook(a), webhook(b))
	for _, group := range []struct{ key, kind string }{{"models", "Model"}, {"agents", "Agent"}} {
		left, right := obj(before[group.key]), obj(after[group.key])
		start := r.Len()
		for _, key := range reviewKeys(left, right) {
			x, y := obj(left[key]), obj(right[key])
			label := memberLabel(group.kind, key, x, y, before != nil)
			ref := strings.ToLower(group.kind)
			old, next := str(obj(x[ref])["slug"]), str(obj(y[ref])["slug"])
			if y == nil {
				r.line(label + ": " + old + " (unbind only)")
				continue
			}
			if x == nil && next == key && !r.verbose {
				r.line(label)
			} else {
				r.field(label, old, next)
			}
			if ref == "agent" {
				r.localAgent("Agent "+key+" · ", before, after, x, y)
			} else {
				r.schema("Model "+key+" · Pricing", x["pricing"], y["pricing"])
				r.schema("Model "+key+" · Effort", x["effort"], y["effort"])
			}
		}
		if group.kind == "Agent" && before != nil && r.Len() != start {
			r.line("Impact: local Agent changes apply to queued inputs at Run start; removed bindings stop execution and keep Sessions/history.")
		}
	}
	r.field("Default Model", appDefault(before, "models", "default_model"), appDefault(after, "models", "default_model"))
	r.compaction("", before, after, "(ordinary)")
	for _, key := range reviewKeys(obj(before["quotas"]), obj(after["quotas"])) {
		r.schema("Quota "+key, obj(before["quotas"])[key], obj(after["quotas"])[key])
	}
	left, right := obj(before["plans"]), obj(after["plans"])
	removed := false
	for _, key := range reviewKeys(left, right) {
		x, y := obj(left[key]), obj(right[key])
		if x == nil || y == nil {
			r.line(memberLabel("Plan", key, x, y, before != nil))
		}
		if y == nil {
			removed = true
			continue
		}
		prefix := "Plan " + key + " · "
		r.field(prefix+"Name", str(x["name"]), str(y["name"]))
		for _, quota := range reviewKeys(obj(x["limits"]), obj(y["limits"])) {
			r.field(prefix+"Quota "+quota, setting(obj(x["limits"]), quota, "unlimited"), setting(obj(y["limits"]), quota, "unlimited"))
		}
		for _, model := range reviewKeys(obj(x["models"]), obj(y["models"])) {
			r.schema(prefix+"Model "+model+" · Effort", obj(obj(x["models"])[model])["effort"], obj(obj(y["models"])[model])["effort"])
		}
		a, b := obj(x["agents"]), obj(y["agents"])
		for _, name := range reviewKeys(a, b) {
			r.rule(prefix+"Agent "+name+" · ", obj(a[name]), obj(b[name]))
		}
	}
	r.field("Default Plan", appDefault(before, "plans", "default_plan"), appDefault(after, "plans", "default_plan"))
	if before["max_concurrent_runs"] != nil || after["max_concurrent_runs"] != nil {
		r.field("Concurrent Runs", setting(before, "max_concurrent_runs", "Organization limit"), setting(after, "max_concurrent_runs", "Organization limit"))
	}
	if removed {
		r.line("Impact: removed Plans deny tokens and queued inputs bound to them; Users/Sessions/accounting are kept.")
	}
}

func (r *review) localAgent(prefix string, before, after, a, b object) {
	models := func(spec, binding object) []string {
		if binding != nil && binding["models"] == nil {
			return slices.Sorted(maps.Keys(obj(spec["models"])))
		}
		return references(binding["models"])
	}
	x, y := models(before, a), models(after, b)
	if a == nil && b["models"] == nil {
		r.line(prefix + "Models: all App Models")
	} else if a != nil && (a["models"] == nil || b["models"] == nil) {
		if a["models"] != nil {
			r.field(prefix+"Models", strings.Join(x, ", "), "all App Models")
		} else if b["models"] != nil {
			r.field(prefix+"Models", "all App Models", strings.Join(y, ", "))
		}
		r.set(prefix+"Effective Models", x, y, true)
	} else {
		r.set(prefix+"Models", x, y, a != nil)
	}
	if a != nil || b["default_model"] != nil {
		r.field(prefix+"Default Model", reviewDefault(str(a["default_model"]), str(before["default_model"]), x), reviewDefault(str(b["default_model"]), str(after["default_model"]), y))
	}
	r.compaction(prefix, a, b, "(inherited)")
	r.set(prefix+"Storages", references(a["storages"]), references(b["storages"]), a != nil || before != nil)
	if a["max_steps"] != nil || b["max_steps"] != nil {
		r.field(prefix+"Agent Steps per Run", setting(a, "max_steps", "default (20)"), setting(b, "max_steps", "default (20)"))
	}
	if a["memory"] != nil || b["memory"] != nil {
		r.field(prefix+"Memory", setting(a, "memory", "none"), setting(b, "memory", "none"))
	}
}

func (r *review) rule(prefix string, a, b object) {
	// Parentheses distinguish an absent rule from a valid slug such as "inherited".
	const inherited = "(inherited)"
	for _, f := range []struct{ key, label string }{{"input", "Input"}, {"default_model", "Default Model"}, {"memory", "Memory"}} {
		if a[f.key] != b[f.key] {
			r.field(prefix+f.label, cmp.Or(setting(a, f.key, ""), inherited), cmp.Or(setting(b, f.key, ""), inherited))
		}
	}
	for _, group := range []string{"Models", "Tools"} {
		key := strings.ToLower(group)
		left, right := obj(a[key])["allowed"], obj(b[key])["allowed"]
		if left != nil && right != nil {
			r.set(prefix+group, references(left), references(right), true)
		} else if left != nil || right != nil {
			allowed := func(items any) string {
				if items == nil {
					return inherited
				}
				return cmp.Or(strings.Join(references(items), ", "), "(none)")
			}
			r.field(prefix+group, allowed(left), allowed(right))
		}
	}
}
