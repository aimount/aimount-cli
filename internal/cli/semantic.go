package cli

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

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
			provider := map[string]string{"openai": "OpenAI", "custom": "Custom"}[str(b["provider"])]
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
		r.schema("  Route contract", a["contract"], b["contract"])
		r.schema("  Token estimate", a["token_estimate"], b["token_estimate"])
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
