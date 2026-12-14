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
func semantic(plan object) string {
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
	for _, group := range []struct{ kind, field, label string }{{"model", "connections", "Connection"}, {"tool", "contracts", "Tool Contract"}, {"agent", "", ""}, {"app", "", ""}} {
		changes := []object{}
		for _, c := range ordered {
			if c["kind"] == group.kind && c["operation"] != "ROTATE" {
				changes = append(changes, c)
			}
		}
		for _, c := range changes {
			line := literal(c["operation"]) + " " + literal(c["kind"]) + " " + literal(c["slug"])
			if c["operation"] == "DELETE" {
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
			if c["operation"] == "CREATE" {
				lifecycle := "active"
				if c["archived"] == true {
					lifecycle = "archived"
				}
				lines = append(lines, "  initial lifecycle: "+lifecycle)
			}
			before, after := obj(c["before"]), obj(c["after"])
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
		lines = append(lines, "credential "+literal(v.r["action"])+" "+literal(v.c["kind"])+" "+literal(v.c["slug"])+"/"+literal(v.r["target"])+" (expected version "+literal(v.r["expected_version"])+")")
	}
	for _, item := range objects(plan["required_secrets"]) {
		lines = append(lines, fmt.Sprintf("  %s (%s) -> %s/%s [%s, %s]", item["var"], item["source"], item["model"], item["connection"], item["provider"], item["origin"]))
	}
	for _, app := range list(plan["missing_tool_endpoints"]) {
		lines = append(lines, "  Optional webhook not configured for "+str(app))
	}
	return strings.Join(lines, "\n") + "\n"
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
