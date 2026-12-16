package cli

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var quotaFields = strings.Fields("name agents metric period enforcement visible")
var rateFields = strings.Fields("input cached_input cache_write output reasoning")
var decimalInput = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)

func amount(value any, path, field string, remote bool) string {
	s := str(value)
	if n, ok := value.(json.Number); ok && !remote {
		s = n.String()
	}
	if len(s) > 32 || !decimalInput.MatchString(s) {
		fail(path, field+": expected a nonnegative decimal with at most six fractional digits")
	}
	return s
}

// Only authored YAML accepts unquoted amounts. Remote JSON must already
// contain strings; project known fields before checking response objects.
func readRates(from, to object, field, path string, remote bool) {
	v, present := from[field]
	if !present {
		return
	}
	keys := rateFields
	if field == "pricing" {
		keys = append(slices.Clone(keys), "multiplier")
	}
	if remote {
		v = fields(obj(v), keys...)
	}
	m := strictObject(v, keys, nil, path)
	if _, multiplier := m["multiplier"]; multiplier {
		if len(m) != 1 {
			fail(path, "pricing: multiplier cannot be combined with rates")
		}
	} else if m["input"] == nil || m["output"] == nil {
		fail(path, field+": input and output rates required")
	}
	for k, n := range m {
		m[k] = amount(n, path, field+"."+k, remote)
	}
	to[field] = m
}

func validateQuota(q object, path, field string) {
	if _, ok := q["name"]; ok {
		display(q, "name", path)
	}
	switch q["metric"] {
	case "requests", "cost_usd", "price_usd":
	default:
		fail(path, field+".metric: expected requests, cost_usd or price_usd")
	}
	if !periodValid(q["period"]) {
		fail(path, field+".period: expected a positive s/m/h/d duration of at most 30d")
	}
	if mode, ok := q["enforcement"]; ok && mode != "hard" && (mode != "soft" || q["metric"] == "requests") {
		fail(path, field+".enforcement: expected hard, or soft for a monetary Quota")
	}
	if visible, ok := q["visible"]; ok {
		boolean(visible, path)
	}
}

func planLimits(v any, quotas object, path, field string, remote bool) object {
	m := obj(v)
	if m == nil || len(m) > 100 {
		fail(path, field+": expected a map of up to 100 Quota limits")
	}
	out := object{}
	for key, value := range m {
		q := obj(quotas[key])
		if q == nil || !nameRE.MatchString(key) {
			fail(path, field+": unknown Quota")
		}
		if q["metric"] == "requests" {
			number, ok := value.(json.Number)
			n, err := strconv.ParseUint(number.String(), 10, 53)
			if !ok || err != nil {
				fail(path, field+"."+key+": expected a nonnegative integer")
			}
			out[key] = int64(n)
		} else {
			out[key] = amount(value, path, field+"."+key, remote)
		}
	}
	return out
}

var effortLevels = strings.Fields("none minimal low medium high xhigh max")

func readEffort(from, to object, model bool, path string, remote bool) {
	v, present := from["effort"]
	if !present {
		return
	}
	keys := []string{"allowed", "default"}
	if remote && obj(v) != nil {
		v = fields(obj(v), keys...)
	}
	m := strictObject(v, keys, nil, path)
	allowed := list(m["allowed"])
	if _, ok := m["allowed"]; ok || model {
		if len(allowed) == 0 || len(allowed) > len(effortLevels) {
			fail(path, "effort.allowed: expected a nonempty list of native levels")
		}
		for i, level := range allowed {
			if !slices.Contains(effortLevels, str(level)) || slices.Contains(allowed[:i], level) {
				fail(path, "effort.allowed: unknown or duplicate level")
			}
		}
	}
	if level, ok := m["default"]; ok {
		if !slices.Contains(effortLevels, str(level)) || allowed != nil && !slices.Contains(allowed, level) {
			fail(path, "effort.default: expected an allowed native level")
		}
	} else if model && len(allowed) != 1 {
		fail(path, "effort.default: required for multiple Model levels")
	}
	to["effort"] = m
}

// Resolve defaults for validation only. Never materialize inherited settings
// in the graph: a later change to a parent must still reach its children.
func narrowEffort(policy object, capabilities, offer []any, inherited string, path, field string) ([]any, string) {
	if policy != nil && len(capabilities) == 0 {
		fail(path, field+": Model does not declare effort")
	}
	if allowed := list(policy["allowed"]); allowed != nil {
		for _, level := range allowed {
			if !slices.Contains(capabilities, level) {
				fail(path, field+".allowed: level not permitted by parent")
			}
		}
		offer = allowed
	}
	if d := str(policy["default"]); d != "" {
		if !slices.Contains(offer, any(d)) {
			fail(path, field+".default: level outside effective list")
		}
		return offer, d
	}
	if len(offer) == 1 {
		return offer, str(offer[0])
	}
	if inherited != "" && len(offer) > 1 && !slices.Contains(offer, any(inherited)) {
		fail(path, field+".default: required when excluding inherited default")
	}
	return offer, inherited
}

func validateModelPolicies(app object, projectModels map[string]object, path string) {
	models := obj(app["models"])
	for _, key := range slices.Sorted(maps.Keys(models)) {
		local := obj(models[key])
		model := projectModels[str(obj(local["model"])["slug"])]
		field := "spec.models." + key
		// An explicit App offer constrains Plans even if only the server
		// can resolve the Model capabilities and inherited default.
		policy := obj(local["effort"])
		offer, def := list(policy["allowed"]), str(policy["default"])
		if model == nil && offer == nil {
			continue
		}
		if model != nil {
			parent := obj(model["effort"])
			levels, d := list(parent["allowed"]), str(parent["default"])
			var initial []any
			if len(levels) > 0 {
				if len(levels) == 1 {
					d = str(levels[0])
				}
				initial = []any{d}
			}
			offer, def = narrowEffort(policy, levels, initial, d, path, field+".effort")
		}
		for plan, p := range obj(app["plans"]) {
			rule := obj(obj(obj(p)["models"])[key])
			if rule != nil {
				narrowEffort(obj(rule["effort"]), offer, offer, def, path, "spec.plans."+plan+".models."+key+".effort")
			}
		}
		if model["cost"] != nil {
			continue
		}
		for _, c := range objects(model["connections"]) {
			if c["enabled"] == false || c["cost"] != nil {
				continue
			}
			if quota := requiresCost(app, key, obj(local["pricing"])); quota != "" {
				fail(path, field+": missing cost for Connection "+str(c["slug"])+" required by Quota "+quota)
			}
			break
		}
	}
}

func requiresCost(app object, key string, pricing object) string {
	plans := obj(app["plans"])
	for agent, raw := range obj(app["agents"]) {
		if allowed := list(obj(raw)["models"]); allowed != nil && !slices.Contains(allowed, any(key)) {
			continue
		}
		// With Plans, at least one must allow this Agent/Model pair.
		permitted := len(plans) == 0
		for _, p := range plans {
			rule := obj(obj(obj(p)["agents"])[agent])
			allowed := list(obj(rule["models"])["allowed"])
			if rule["input"] != false && (allowed == nil || slices.Contains(allowed, any(key))) {
				permitted = true
				break
			}
		}
		if !permitted {
			continue
		}
		for k, raw := range obj(app["quotas"]) {
			q := obj(raw)
			if q["metric"] == "requests" || q["metric"] == "price_usd" && pricing["input"] != nil {
				continue
			}
			if scoped := list(q["agents"]); scoped == nil || slices.Contains(scoped, any(agent)) {
				return k
			}
		}
	}
	return ""
}
