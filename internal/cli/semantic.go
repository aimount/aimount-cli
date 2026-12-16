package cli

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

func differences(before, after any, path string) []string {
	if wire(before) == wire(after) {
		return nil
	}
	a, aok := before.([]any)
	b, bok := after.([]any)
	if aok && bok {
		// Unordered sets: Agent Tools, local Agent Models/Storages and Plan filters.
		if path == "tools" || strings.HasSuffix(path, ".allowed") || strings.HasSuffix(path, ".models") || strings.HasSuffix(path, ".storages") {
			key := func(v any) string {
				if s, ok := v.(string); ok {
					return s
				}
				r := obj(v)
				if r["contract"] != nil {
					return str(r["slug"]) + "@" + str(r["contract"])
				}
				return str(r["slug"])
			}
			left, right := []string{}, []string{}
			for _, v := range a {
				left = append(left, key(v))
			}
			for _, v := range b {
				right = append(right, key(v))
			}
			added, removed := []string{}, []string{}
			for _, v := range right {
				if !slices.Contains(left, v) {
					added = append(added, v)
				}
			}
			for _, v := range left {
				if !slices.Contains(right, v) {
					removed = append(removed, v)
				}
			}
			if len(added)+len(removed) == 0 {
				return nil
			}
			sort.Strings(added)
			sort.Strings(removed)
			return []string{literal(path) + ": +" + wire(added) + " -" + wire(removed)}
		}
	}
	if aok || bok {
		return []string{literal(path) + ": " + wire(before) + " → " + wire(after)}
	}
	if obj(before) != nil && obj(after) != nil {
		names := object{}
		for k := range obj(before) {
			names[k] = true
		}
		for k := range obj(after) {
			names[k] = true
		}
		lines := []string{}
		for _, k := range slices.Sorted(maps.Keys(names)) {
			p := k
			if path != "" {
				p = path + "." + k
			}
			lines = append(lines, differences(obj(before)[k], obj(after)[k], p)...)
		}
		return lines
	}
	if strings.HasSuffix(path, "instruction") {
		left, right := str(before), str(after)
		ls, rs := strings.Split(left, "\n"), strings.Split(right, "\n")
		var out strings.Builder
		fmt.Fprintf(&out, "%s:\n--- saved\n+++ desired\n@@ -1,%d +1,%d @@\n", literal(path), len(ls), len(rs))
		for _, l := range ls {
			fmt.Fprintln(&out, "-"+literal(l))
		}
		for i, l := range rs {
			out.WriteString("+" + literal(l))
			if i+1 < len(rs) {
				out.WriteByte('\n')
			}
		}
		return []string{out.String()}
	}
	return []string{literal(path) + ": " + wire(before) + " → " + wire(after)}
}

func semantic(plan object, verbose bool) string {
	ordered := objects(plan["changes"])
	rank := map[string]int{"model": 0, "tool": 1, "agent": 2, "app": 3}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if rank[str(a["kind"])] != rank[str(b["kind"])] {
			return rank[str(a["kind"])] < rank[str(b["kind"])]
		}
		if a["slug"] != b["slug"] {
			return str(a["slug"]) < str(b["slug"])
		}
		return str(a["operation"]) < str(b["operation"])
	})
	lines := []string{}
	counts := map[string]int{}
	for _, group := range []struct{ kind, field, label string }{{"model", "connections", "Connection"}, {"tool", "contracts", "Tool Contract"}, {"agent", "", ""}, {"app", "", ""}} {
		changes := []object{}
		for _, c := range ordered {
			if c["kind"] != group.kind {
				continue
			}
			op := str(c["operation"])
			counts[op]++
			before, after := obj(c["before"]), obj(c["after"])
			resource := group.kind + " " + literal(c["slug"])
			line := literal(op) + " " + resource
			switch op {
			case "CREATE":
				line = "+ " + resource
				if name := str(after["name"]); name != "" && name != c["slug"] {
					line += " (" + literal(name) + ")"
				}
				if c["archived"] == true {
					line += " [archived]"
				}
			case "UPDATE":
				line = "~ " + resource
			case "ARCHIVE", "RESTORE", "ROTATE":
				line = "~ " + resource + " (" + strings.ToLower(op) + ")"
			case "DELETE":
				line = "- " + resource
				switch c["kind"] {
				case "app":
					line += " — IRREVERSIBLE App-owned Users/conversations/Files/configuration erasure intent (physical cleanup asynchronous; shared Agents/Models/Tools preserved)"
				case "agent":
					line += " — IRREVERSIBLE Agent-owned configuration erasure intent (physical cleanup asynchronous; ordinary conversation history preserved)"
				}
			}
			lines = append(lines, line)
			if c["env_endpoint_changed"] == true {
				lines = append(lines, "  tool_endpoint: effective env-backed address changed (addresses redacted)")
			}
			// ROTATE carries the whole Model as context, not as a configuration diff.
			if op == "ROTATE" {
				continue
			}
			if op == "CREATE" && !verbose {
				lines = append(lines, creationDetails(after)...)
				continue
			}
			changes = append(changes, c)
			names := object{}
			for k := range before {
				names[k] = true
			}
			for k := range after {
				names[k] = true
			}
			for _, k := range slices.Sorted(maps.Keys(names)) {
				if k == group.field {
					continue
				}
				changed := differences(before[k], after[k], k)
				for _, line := range changed {
					lines = append(lines, "  "+line)
				}
				if len(changed) == 0 || c["kind"] != "app" || c["operation"] != "UPDATE" {
					continue
				}
				switch k {
				case "agents":
					lines = append(lines, "  local Agent changes apply to queued inputs at Run start; removed keys stop execution and keep Sessions/history")
				case "plans":
					for p := range obj(before[k]) {
						if _, ok := obj(after[k])[p]; !ok {
							lines = append(lines, "  removed Plans deny tokens and queued inputs bound to them; Users/Sessions/accounting are kept")
							break
						}
					}
				}
			}
			if c["kind"] == "app" && c["operation"] == "UPDATE" {
				lines = append(lines, inheritedModels(before, after)...)
			}
		}
		field := "name"
		if group.kind == "model" {
			field = "slug"
		}
		type member struct {
			c    object
			name string
		}
		members := []member{}
		for _, c := range changes {
			seen := map[string]bool{}
			for _, v := range append(objects(obj(c["before"])[group.field]), objects(obj(c["after"])[group.field])...) {
				seen[str(v[field])] = true
			}
			for n := range seen {
				members = append(members, member{c, n})
			}
		}
		sort.Slice(members, func(i, j int) bool {
			a, b := members[i], members[j]
			if a.c["slug"] != b.c["slug"] {
				return str(a.c["slug"]) < str(b.c["slug"])
			}
			if a.name != b.name {
				return a.name < b.name
			}
			return str(a.c["operation"]) < str(b.c["operation"])
		})
		for _, m := range members {
			var left, right any
			for _, v := range objects(obj(m.c["before"])[group.field]) {
				if v[field] == m.name {
					left = v
				}
			}
			for _, v := range objects(obj(m.c["after"])[group.field]) {
				if v[field] == m.name {
					right = v
				}
			}
			if wire(left) == wire(right) {
				continue
			}
			op := "UPDATE"
			if left == nil {
				op = "CREATE"
			} else if right == nil {
				op = "REMOVE"
			}
			lines = append(lines, group.label+" "+literal(m.c["slug"])+"/"+literal(m.name)+" "+op)
			for _, line := range differences(left, right, group.field+"."+m.name) {
				lines = append(lines, "  "+line)
			}
		}
	}
	type credential struct{ c, r object }
	reviews := []credential{}
	for _, c := range ordered {
		for _, r := range objects(c["credential_review"]) {
			reviews = append(reviews, credential{c, r})
		}
	}
	sort.Slice(reviews, func(i, j int) bool {
		a, b := reviews[i], reviews[j]
		ka := str(a.c["kind"]) + "/" + str(a.c["slug"]) + "/" + str(a.r["target"]) + "/" + str(a.r["action"])
		kb := str(b.c["kind"]) + "/" + str(b.c["slug"]) + "/" + str(b.r["target"]) + "/" + str(b.r["action"])
		return ka < kb
	})
	for _, v := range reviews {
		// New Model keys already appear under Required secrets; zero means no prior key.
		if !verbose && v.c["operation"] == "CREATE" && v.r["action"] == "replace" && numberIs(v.r["expected_version"], 0) {
			continue
		}
		lines = append(lines, "credential "+literal(v.r["action"])+" "+literal(v.c["kind"])+" "+literal(v.c["slug"])+"/"+literal(v.r["target"])+" (expected version "+literal(v.r["expected_version"])+")")
	}
	if resets := objects(plan["quota_resets"]); len(resets) > 0 {
		lines = append(lines, "WARNING: Quota retirement — current usage and outstanding Grants do not transfer for any affected User. History and in-flight settlement stay with the original period.")
		for _, reset := range resets {
			line := "  " + literal(reset["app"]) + "/" + literal(reset["key"]) + ": " + literal(reset["reason"])
			if before, after := str(reset["before"]), str(reset["after"]); before != "" || after != "" {
				line += " (" + literal(before) + " → " + literal(after) + ")"
			}
			lines = append(lines, line)
		}
	}
	if len(ordered) > 0 {
		lines = append(lines, planTotals(counts))
	}
	if needed := objects(plan["required_secrets"]); len(needed) > 0 {
		lines = append(lines, "Required secrets:")
		for _, item := range needed {
			lines = append(lines, fmt.Sprintf("  %s (%s) -> %s/%s [%s, %s]", item["var"], item["source"], item["model"], item["connection"], item["provider"], item["origin"]))
		}
	}
	for _, app := range list(plan["missing_tool_endpoints"]) {
		lines = append(lines, "Optional webhook not configured for "+literal(app))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// On first creation, keep destinations, access and routing visible without
// printing whole instructions, schemas or a diff against null.
func creationDetails(spec object) []string {
	var lines []string
	for _, key := range []string{"enabled", "current_contract", "tools", "tool_endpoint", "limits", "cost", "effort", "models", "default_model", "agents", "quotas", "plans", "default_plan"} {
		if value := wire(spec[key]); value != "null" && value != "{}" && value != "[]" {
			lines = append(lines, "  "+key+": "+value)
		}
	}
	for _, c := range objects(spec["connections"]) {
		lines = append(lines, "  Connection "+literal(c["slug"])+": "+wire(fields(c, "provider", "model", "api", "base_url", "enabled", "route_weight", "cost", "credentials")))
	}
	for _, c := range objects(spec["contracts"]) {
		lines = append(lines, "  Tool Contract "+literal(c["name"])+": "+literal(c["type"]))
	}
	return lines
}

func planTotals(counts map[string]int) string {
	summary := fmt.Sprintf("Plan: %d to create, %d to update, %d to delete", counts["CREATE"], counts["UPDATE"], counts["DELETE"])
	for _, op := range slices.Sorted(maps.Keys(counts)) {
		switch op {
		case "CREATE", "UPDATE", "DELETE":
			continue
		}
		summary += fmt.Sprintf(", %d to %s", counts[op], strings.ToLower(literal(op)))
	}
	return summary + "."
}

// inheritedModels shows effective Model set changes of local Agents that inherit spec.models.
func inheritedModels(before, after object) []string {
	if before["models"] == nil || after["models"] == nil {
		return nil
	}
	effective := func(spec, local object) []any {
		if v, ok := local["models"]; ok {
			return list(v)
		}
		keys := []any{}
		for _, k := range slices.Sorted(maps.Keys(obj(spec["models"]))) {
			keys = append(keys, k)
		}
		return keys
	}
	lines := []string{}
	for _, k := range slices.Sorted(maps.Keys(obj(after["agents"]))) {
		left, right := obj(obj(before["agents"])[k]), obj(obj(after["agents"])[k])
		if left == nil || right == nil || left["models"] != nil && right["models"] != nil {
			continue
		}
		for _, line := range differences(effective(before, left), effective(after, right), "agents."+k+".models") {
			lines = append(lines, "  effective "+line)
		}
	}
	return lines
}
