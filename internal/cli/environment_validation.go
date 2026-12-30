package cli

import (
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

func stackMap(v any, p string) object {
	m := obj(v)
	if m == nil || len(m) > 100 {
		fail(p, "expected up to 100 keyed entries")
	}
	for key := range m {
		technical(key, p)
	}
	return m
}

func stackRefs(v any, available object, min int, p string) object {
	refs := object{}
	for _, name := range collection(v, p, min) {
		key := str(name)
		if available[key] == nil || refs[key] != nil {
			fail(p, "unknown or duplicate reference")
		}
		refs[key] = available[key]
	}
	return refs
}

func stackEndpoint(v any, p string) {
	endpoint(v, p)
	u, _ := url.Parse(str(v))
	host := u.Hostname()
	if addr, e := netip.ParseAddr(host); e == nil {
		addr = addr.Unmap()
		if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
			fail(p, "expected public address")
		}
	}
}

const languageRateFields = "input_tokens output_tokens cached_input_tokens cache_write_tokens reasoning_tokens"

func stackRates(m object, field, kind, p string) {
	raw, ok := m[field]
	if !ok {
		return
	}
	card := obj(raw)
	if field == "pricing" && card["multiplier"] != nil && len(card) == 1 {
		card["multiplier"] = amount(card["multiplier"], p, field)
		return
	}
	keys := languageRateFields
	required := "input_tokens output_tokens"
	if kind == "speech_to_text" {
		keys = "audio_input_tokens output_tokens"
		if card["audio_minutes"] != nil {
			keys = "audio_minutes"
		}
		required = keys
	}
	validate := func(v any, extra string) object {
		rates := strictObject(v, strings.Fields(keys+" "+extra), strings.Fields(required), p)
		for _, k := range strings.Fields(keys) {
			if x, ok := rates[k]; ok {
				rates[k] = amount(x, p, k)
			}
		}
		return rates
	}
	if field != "cost" || kind != "language" {
		validate(raw, "")
		return
	}
	validate(raw, "tiers")
	if v, ok := card["tiers"]; ok {
		prev := int64(-1)
		for _, entry := range collection(v, p, 1) {
			tier := validate(entry, "above_input_tokens")
			n, ok := exactInt(tier["above_input_tokens"], maxSafe, 0)
			if !ok || n <= prev {
				fail(p, "invalid cost threshold order")
			}
			prev = n
		}
	}
}

var speechEstimateFields = strings.Fields("audio_input_tokens_per_second output_tokens_per_second")
var stackConnectionFields = append(slices.Clone(portableConnectionFields), "token_estimate", "contract")
var routeFields = strings.Fields("context_window_tokens max_input_tokens max_output_tokens input_modalities effort tools")

func exportedConnection(item object) object {
	n := fields(item, stackConnectionFields...)
	if raw, ok := n["contract"]; ok {
		n["contract"] = fields(obj(raw), routeFields...)
	}
	if raw, ok := n["token_estimate"]; ok {
		n["token_estimate"] = fields(obj(raw), speechEstimateFields...)
	}
	return n
}

func customContract(s, n object, p string) {
	if n["provider"] != "custom" || s["type"] != "language" {
		fail(p, "contract requires a Custom language Connection")
	}
	c := strictObject(n["contract"], routeFields, nil, p)
	limits := obj(s["limits"])
	check := func(ok bool, field string) {
		if !ok && n["enabled"] != false {
			fail(p, "Connection "+str(n["slug"])+" does not support Model "+field)
		}
	}
	for _, k := range []string{"context_window_tokens", "max_input_tokens", "max_output_tokens"} {
		if v, ok := c[k]; ok {
			required, _ := exactInt(limits[k], maxSafe, 1)
			if k == "max_input_tokens" {
				window := positive(limits["context_window_tokens"], p, maxSafe)
				if required == 0 || required >= window {
					required = window - 1
				}
			}
			check(positive(v, p, maxSafe) >= required, k)
		}
	}
	if v, ok := c["tools"]; ok {
		boolean(v, p)
		check(v == true, "tools")
	}
	for _, k := range []string{"input_modalities", "effort"} {
		v, ok := c[k]
		if !ok {
			continue
		}
		allowed := collection(v, p, 0)
		required := list(obj(s["effort"])["allowed"])
		if k == "input_modalities" {
			if !validModalities(allowed, []any{"text"}) {
				fail(p, "invalid Connection modalities")
			}
			required = list(obj(s["capabilities"])[k])
		} else {
			for i, level := range allowed {
				if !slices.Contains(effortLevels, str(level)) || slices.Contains(allowed[:i], level) {
					fail(p, "invalid Connection effort")
				}
			}
		}
		for _, v := range required {
			check(slices.Contains(allowed, v), k+"."+str(v))
		}
	}
}

func stackModel(s object, p string, inputs *[]stackInput) {
	strictObject(s, strings.Fields("name enabled description type limits capabilities cost pricing effort connections"), strings.Fields("type limits connections"), p)
	kind := str(s["type"])
	switch kind {
	case "language":
		l := strictObject(s["limits"], strings.Fields("context_window_tokens max_input_tokens max_output_tokens default_output_tokens"), nil, p)
		window := positive(l["context_window_tokens"], p, maxSafe)
		maxOut := positive(l["max_output_tokens"], p, window)
		positive(l["default_output_tokens"], p, maxOut)
		if n, ok := l["max_input_tokens"]; ok {
			positive(n, p, window)
		}
		caps := strictObject(s["capabilities"], modalityFields, modalityFields, p)
		if !validModalities(collection(caps["input_modalities"], p, 1), caps["output_modalities"]) {
			fail(p, "invalid Model modalities")
		}
		readEffort(s, p)
	case "speech_to_text":
		if s["effort"] != nil || s["capabilities"] != nil {
			fail(p, "unexpected speech settings")
		}
		fields := strings.Fields("max_audio_duration_seconds max_file_size_mb")
		l := strictObject(s["limits"], fields, fields, p)
		for _, k := range fields {
			positive(l[k], p, maxSafe)
		}
	default:
		fail(p, "invalid Model type")
	}
	stackRates(s, "cost", kind, p)
	stackRates(s, "pricing", kind, p)
	names := map[string]bool{}
	for _, raw := range collection(s["connections"], p, 1) {
		n := strictObject(raw, stackConnectionFields, strings.Fields("slug name provider model credentials"), p)
		if raw, ok := n["token_estimate"]; ok {
			if kind != "speech_to_text" {
				fail(p, "unexpected speech estimate")
			}
			e := strictObject(raw, speechEstimateFields, speechEstimateFields, p)
			for _, key := range speechEstimateFields {
				v := amount(e[key], p, key)
				if strings.Trim(v, "0.") == "" {
					fail(p, "expected positive speech estimate")
				}
				e[key] = v
			}
		}
		technical(n["slug"], p)
		display(n, "name", p)
		text(n["model"], 256, p, true)
		slug := str(n["slug"])
		if names[slug] {
			fail(p, "duplicate Connection")
		}
		names[slug] = true
		if v, ok := n["enabled"]; ok {
			boolean(v, p)
		}
		if w, ok := n["route_weight"]; ok {
			positive(w, p, maxSafe)
		}
		stackRates(n, "cost", kind, p)
		cr := strictObject(n["credentials"], []string{"api_key", "none"}, nil, p)
		if len(cr) != 1 {
			fail(p, "expected one credential mode")
		}
		if key, ok := cr["api_key"]; ok {
			loc := strictObject(key, []string{"var"}, []string{"var"}, p)
			*inputs = append(*inputs, stackInput{connection: n, locator: envName(loc["var"], p)})
		} else {
			strictObject(cr["none"], nil, nil, p)
		}
		switch n["provider"] {
		case "openai":
			if cr["api_key"] == nil || n["base_url"] != nil || n["api"] != nil {
				fail(p, "invalid OpenAI route")
			}
		default:
			if n["provider"] != "custom" && (kind != "language" || !nameRE.MatchString(str(n["provider"])) || n["provider"] == "openai_compatible" || cr["api_key"] == nil) {
				fail(p, "unsupported provider")
			}
			stackEndpoint(n["base_url"], p)
			native := n["api"] == "anthropic_messages" || n["api"] == "google_generative_ai"
			if kind == "speech_to_text" && n["api"] != "audio_transcriptions" || kind == "language" && !(native && cr["api_key"] != nil) && !slices.Contains([]string{"responses", "chat_completions"}, str(n["api"])) {
				fail(p, "invalid compatible route")
			}
		}
		if _, ok := n["contract"]; ok {
			customContract(s, n, p)
		}
		if invalidConnectionOption(n) != "" || n["enabled"] != false && s["effort"] != nil && n["thinking"] == "disabled" {
			fail(p, "incompatible Connection option")
		}
	}
}

func stackTool(s object, p string) {
	strictObject(s, strings.Fields("name enabled description input_schema output_schema metadata_schema timeout_seconds visibility"), strings.Fields("description input_schema output_schema"), p)
	text(s["description"], 16384, p, true)
	if s["timeout_seconds"] == nil {
		s["timeout_seconds"] = 10
	} else {
		positive(s["timeout_seconds"], p, 30)
	}
	if s["visibility"] == nil {
		s["visibility"] = "summary"
	}
	if !slices.Contains([]string{"summary", "public", "hidden"}, str(s["visibility"])) {
		fail(p, "invalid Tool visibility")
	}
	for _, k := range []string{"input_schema", "output_schema", "metadata_schema"} {
		if raw, ok := s[k]; ok {
			schema := obj(raw)
			if schema == nil || k != "output_schema" && schema["type"] != "object" || k == "input_schema" && schema["additionalProperties"] != false {
				fail(p, "invalid Tool schema")
			}
			if e := validateSchema(schema, p); e != nil {
				panic(e)
			}
		}
	}
}

func compactionPolicy(raw any, models object, path string) object {
	c := strictObject(raw, []string{"model", "effort"}, nil, path)
	if len(c) == 0 {
		fail(path, "expected compaction model or effort")
	}
	if v, ok := c["effort"]; ok && !slices.Contains(effortLevels, str(v)) {
		fail(path, "invalid compaction effort")
	}
	if v, ok := c["model"]; ok {
		m := obj(models[str(v)])
		if m["type"] != "language" {
			fail(path, "expected a language Model for compaction")
		}
		if e := c["effort"]; e != nil && !slices.Contains(list(obj(m["effort"])["allowed"]), e) {
			fail(path, "unsupported compaction effort")
		}
	}
	return c
}

func validateEnvironment(stack object) {
	models := obj(stack["models"])
	agents := obj(stack["agents"])
	var inputs []stackInput
	for slug, v := range models {
		stackModel(obj(v), "models/"+slug+".yaml", &inputs)
	}
	for slug, v := range obj(stack["tools"]) {
		stackTool(obj(v), "tools/"+slug+".yaml")
	}
	for slug, v := range obj(stack["storages"]) {
		strictObject(v, strings.Fields("name enabled description"), nil, "storages/"+slug+".yaml")
	}
	var inherited object
	if raw := obj(stack["app"])["compaction"]; raw != nil {
		inherited = compactionPolicy(raw, models, "app.yaml")
	}
	for slug, v := range agents {
		p := "agents/" + slug + "/agent.yaml"
		s := strictObject(v, strings.Fields("name enabled description instruction tools storages memory modes default_mode compaction"), []string{"modes"}, p)
		policy := inherited
		if raw, ok := s["compaction"]; ok {
			policy = compactionPolicy(raw, models, p)
		}
		for _, k := range []string{"tools", "storages"} {
			if refs, ok := s[k]; ok {
				stackRefs(refs, obj(stack[k]), 0, p)
			}
		}
		if val, ok := s["memory"]; ok {
			memoryLevel(val, p, "memory")
		}
		modes := stackMap(s["modes"], p)
		if len(modes) == 0 || (len(modes) > 1 || s["default_mode"] != nil) && modes[str(s["default_mode"])] == nil {
			fail(p, "invalid default Mode")
		}
		for _, m := range modes {
			mode := strictObject(m, strings.Fields("name description model effort max_output_tokens"), []string{"name", "model"}, p)
			display(mode, "name", p)
			model := obj(models[str(mode["model"])])
			if model["type"] != "language" {
				fail(p, "expected a language Model")
			}
			if n, ok := mode["max_output_tokens"]; ok {
				positive(n, p, positive(obj(model["limits"])["max_output_tokens"], p, maxSafe))
			}
			if e, ok := mode["effort"]; ok && !slices.Contains(list(obj(model["effort"])["allowed"]), e) {
				fail(p, "unsupported Mode effort")
			}
			if policy != nil && policy["model"] == nil && !slices.Contains(list(obj(model["effort"])["allowed"]), policy["effort"]) {
				fail(p, "unsupported inherited compaction effort")
			}
		}
	}
	if v, ok := stack["access"]; ok {
		stackAccess(obj(v), stack)
	}
	if v, ok := stack["app"]; ok {
		const p = "app.yaml"
		app := maps.Clone(obj(v))
		for _, key := range []string{"tool_endpoint", "event_endpoint", "transcription", "compaction"} {
			if app[key] == nil {
				delete(app, key)
			}
		}
		strictObject(app, strings.Fields("tool_endpoint event_endpoint transcription compaction"), nil, p)
		for _, k := range []string{"tool_endpoint", "event_endpoint"} {
			if raw, ok := app[k]; ok {
				allowed := []string{"url", "var"}
				if k == "event_endpoint" {
					allowed = append(allowed, "events")
				}
				dest := strictObject(raw, allowed, nil, p)
				if events, ok := dest["events"]; ok {
					stackRefs(events, object{"run.completed": true, "run.failed": true, "run.cancelled": true}, 1, p)
				}
				_, hasURL := dest["url"]
				_, hasVar := dest["var"]
				if hasURL == hasVar {
					fail(p, "expected one endpoint setting")
				}
				if loc, ok := dest["var"]; ok {
					inputs = append(inputs, stackInput{url: dest, locator: envName(loc, p)})
				} else {
					stackEndpoint(dest["url"], p)
				}
			}
		}
		if raw, ok := app["transcription"]; ok {
			t := strictObject(raw, strings.Fields("model language prompt max_duration_seconds"), []string{"model"}, p)
			model := obj(models[str(t["model"])])
			if model["type"] != "speech_to_text" {
				fail(p, "expected a transcription Model")
			}
			for _, n := range objects(model["connections"]) {
				if n["enabled"] != false && n["provider"] == "custom" && n["model"] == "cx/transcribe" && (t["prompt"] != nil || t["language"] != nil && t["language"] != "auto") {
					fail(p, "this transcription connection requires automatic language detection and no prompt")
				}
			}
			if n, ok := t["max_duration_seconds"]; ok {
				positive(n, p, positive(obj(model["limits"])["max_audio_duration_seconds"], p, maxSafe))
			}
			for _, k := range []string{"language", "prompt"} {
				if val, ok := t[k]; ok {
					text(val, 16384, p, true)
				}
			}
		}
	}
	checkInputDestinations(inputs)
}

func stackAccess(access, stack object) {
	const p = "access.yaml"
	strictObject(access, strings.Fields("plans default_plan quotas"), nil, p)
	dict := func(m object, key string) object {
		if v, ok := m[key]; ok {
			return stackMap(v, p)
		}
		return nil
	}
	plans, quotas := dict(access, "plans"), dict(access, "quotas")
	agents := obj(stack["agents"])
	if (len(plans) > 1 || access["default_plan"] != nil) && plans[str(access["default_plan"])] == nil {
		fail(p, "invalid default Plan")
	}
	limit := func(q, m object, k string) {
		if q["metric"] == "cost" || q["metric"] == "price" {
			m[k] = amount(m[k], p, "limit")
		} else if _, ok := exactInt(m[k], maxSafe, 0); !ok {
			fail(p, "invalid Quota limit")
		}
	}
	for _, raw := range quotas {
		q := strictObject(raw, strings.Fields("name metric period limit visible enforcement agents models modes model_types"), []string{"metric", "period"}, p)
		if q["name"] != nil {
			display(q, "name", p)
		}
		if q["visible"] != nil {
			boolean(q["visible"], p)
		}
		metric := str(q["metric"])
		if !slices.Contains([]string{"requests", "steps", "cost", "price", "transcription_seconds"}, metric) {
			fail(p, "unknown Quota metric")
		}
		if !periodValid(q["period"]) && (q["period"] != "run" || metric == "requests" || metric == "transcription_seconds") {
			fail(p, "invalid Quota period")
		}
		if e := q["enforcement"]; e != nil && e != "hard" && !(e == "soft" && (metric == "price" || metric == "cost")) {
			fail(p, "invalid Quota enforcement")
		}
		if q["limit"] != nil {
			limit(q, q, "limit")
		}
		for _, k := range []string{"agents", "models"} {
			if q[k] != nil {
				stackRefs(q[k], obj(stack[k]), 1, p)
			}
		}
		if q["model_types"] != nil {
			stackRefs(q["model_types"], object{"language": true, "speech_to_text": true}, 1, p)
		}
		if modes := dict(q, "modes"); modes != nil {
			if len(modes) == 0 {
				fail(p, "empty Mode filter")
			}
			for key, v := range modes {
				stackRefs(v, obj(obj(agents[key])["modes"]), 1, p)
			}
		}
	}
	for _, raw := range plans {
		plan := strictObject(raw, strings.Fields("name agents limits capabilities"), nil, p)
		if plan["name"] != nil {
			display(plan, "name", p)
		}
		if c := plan["capabilities"]; c != nil {
			for _, v := range strictObject(c, strings.Fields("memory files support transcription"), nil, p) {
				boolean(v, p)
			}
		}
		limits := dict(plan, "limits")
		for key, v := range limits {
			q := obj(quotas[key])
			if q == nil {
				fail(p, "unknown Quota")
			}
			if v != "unlimited" {
				limit(q, limits, key)
			}
		}
		for slug, raw := range dict(plan, "agents") {
			a := obj(agents[slug])
			if a == nil {
				fail(p, "unknown Agent")
			}
			r := strictObject(raw, strings.Fields("tools storages memory modes default_mode"), nil, p)
			for _, k := range []string{"tools", "storages"} {
				if refs, ok := r[k]; ok {
					allowed := object{}
					for _, key := range list(a[k]) {
						allowed[str(key)] = true
					}
					stackRefs(refs, allowed, 0, p)
				}
			}
			if v, ok := r["memory"]; ok {
				memoryLevel(v, p, "memory")
				if v != "none" && slices.Index(memoryLevels, v) > slices.Index(memoryLevels, a["memory"]) {
					fail(p, "Plan exceeds Agent Memory access")
				}
			}
			modes := obj(a["modes"])
			if r["modes"] != nil {
				modes = stackRefs(r["modes"], modes, 1, p)
			}
			if r["default_mode"] != nil {
				technical(r["default_mode"], p)
			}
			if _, ok := resolve(str(r["default_mode"]), str(a["default_mode"]), slices.Collect(maps.Keys(modes))); !ok {
				fail(p, "invalid Plan default Mode")
			}
		}
	}
}
