package cli

import (
	"fmt"
	"io"
	"strings"
)

func reviewConfiguration(kind string, raw object) object {
	switch kind {
	case "compaction":
		return fields(raw, "model", "effort")
	case "transcription":
		return fields(raw, "model", "language", "max_duration_seconds", "prompt")
	case "agent":
		v := fields(raw, "name", "description", "enabled", "instruction", "memory", "default_mode", "tools", "storages")
		if raw["compaction"] != nil {
			v["compaction"] = fields(obj(raw["compaction"]), "model", "effort")
		}
		modes := object{}
		for slug, m := range obj(raw["modes"]) {
			modes[slug] = fields(obj(m), "name", "description", "model", "effort", "max_output_tokens")
		}
		v["modes"] = modes
		return v
	case "tool":
		return fields(raw, "name", "description", "enabled", "visibility", "timeout_seconds", "input_schema", "output_schema", "metadata_schema")
	case "storage":
		return fields(raw, "name", "description", "enabled")
	case "access":
		return fields(raw, "plans", "quotas", "default_plan")
	case "integration":
		v := object{}
		for _, name := range []string{"tool_endpoint", "event_endpoint"} {
			if ep := obj(raw[name]); ep != nil {
				filtered := fields(ep, "events")
				if ep["url_source"] == "env" {
					filtered["url_source"] = "env"
				} else if ep["url_source"] == nil {
					filtered["url"] = reviewedURL(str(ep["url"]))
				}
				v[name] = filtered
			}
		}
		return v
	case "model":
		v := fields(raw, "name", "description", "type", "enabled", "effort", "capabilities", "limits", "pricing", "cost")
		connections := []any{}
		for _, item := range objects(raw["connections"]) {
			n := exportedConnection(item)
			n["credentials"] = fields(obj(n["credentials"]), "mode")
			connections = append(connections, n)
		}
		v["connections"] = connections
		return v
	}
	return nil
}

func writeResourceDiff(w io.Writer, change object) {
	before, after := obj(change["before"]), obj(change["after"])
	if after == nil && change["kind"] != "compaction" {
		return
	}
	var r review
	if after["enabled"] != nil {
		r.field("Status", enabledLabel(before), enabledLabel(after))
	}
	r.field("Name", str(before["name"]), str(after["name"]))
	r.description("Description", before, after)
	switch change["kind"] {
	case "compaction":
		r.schema("Compaction", before, after)
	case "agent":
		r.schema("Compaction", before["compaction"], after["compaction"])
		if old, next := str(before["instruction"]), str(after["instruction"]); old != next {
			r.line(instructionDiff(old, next, false))
		}
		r.set("Tools", references(before["tools"]), references(after["tools"]), before != nil)
		r.set("Storages", references(before["storages"]), references(after["storages"]), before != nil)
		r.field("Memory", str(before["memory"]), str(after["memory"]))
		r.field("Default Mode", str(before["default_mode"]), str(after["default_mode"]))
		r.schema("Modes", obj(before["modes"]), after["modes"])
	case "model":
		r.model(before, after)
		for _, n := range objects(after["connections"]) {
			if n["provider"] == "custom" && n["enabled"] != false && after["type"] == "language" {
				r.line("Applying confirms that all enabled Custom Connections support the Model limits, modalities, effort and Tools.")
				break
			}
		}
		r.schema("Pricing", before["pricing"], after["pricing"])
		for _, k := range []string{"default_output_tokens", "max_input_tokens", "max_audio_duration_seconds", "max_file_size_mb"} {
			r.schema(k, obj(before["limits"])[k], obj(after["limits"])[k])
		}
	case "tool":
		for _, key := range []string{"visibility", "timeout_seconds", "input_schema", "output_schema", "metadata_schema"} {
			r.schema(strings.ReplaceAll(key, "_", " "), before[key], after[key])
		}
	case "access":
		r.field("Default Plan", str(before["default_plan"]), str(after["default_plan"]))
		r.schema("Plans", before["plans"], after["plans"])
		r.schema("Quotas", before["quotas"], after["quotas"])
	case "transcription":
		r.schema("Dictation", before, after)
	case "integration":
		for _, name := range []string{"tool_endpoint", "event_endpoint"} {
			r.schema(name, before[name], after[name])
		}
	}
	fmt.Fprint(w, r.String())
}
