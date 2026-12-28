package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

func parseYAML(raw, path string) (result object, err error) {
	err = caught(func() {
		if len(raw) > 256<<10 || strings.ContainsAny(raw, "\x00\t") || !utf8.ValidString(raw) {
			fail(path, "invalid YAML", "syntax")
		}
		dec := yaml.NewDecoder(strings.NewReader(raw))
		var doc, extra yaml.Node
		if e := dec.Decode(&doc); e != nil || len(doc.Content) != 1 {
			fail(path, "invalid YAML", "syntax")
		}
		if e := dec.Decode(&extra); e != io.EOF {
			fail(path, "invalid YAML", "syntax")
		}
		v := yamlValue(doc.Content[0], path, 0, "")
		result = obj(v)
		if result == nil {
			fail(path, "expected mapping", "syntax")
		}
	})
	return
}
func yamlValue(n *yaml.Node, path string, depth int, field string) any {
	if depth > 40 || n.Anchor != "" || n.Kind == yaml.AliasNode || n.Style&yaml.TaggedStyle != 0 {
		fail(path, "invalid YAML", "syntax")
	}
	switch n.Kind {
	case yaml.MappingNode:
		m := object{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode {
				fail(path, "mapping keys must be strings", "syntax")
			}
			key, ok := yamlValue(k, path, depth+1, "").(string)
			if !ok {
				fail(path, "mapping keys must be strings", "syntax")
			}
			if _, ok := m[key]; ok {
				fail(path, "invalid YAML", "syntax")
			}
			child := n.Content[i+1]
			childField := key
			if child.Kind == yaml.ScalarNode {
				childField = field
			}
			m[key] = yamlValue(child, path, depth+1, childField)
		}
		return m
	case yaml.SequenceNode:
		a := []any{}
		for _, v := range n.Content {
			a = append(a, yamlValue(v, path, depth+1, ""))
		}
		return a
	case yaml.ScalarNode:
		if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			return n.Value
		}
		// Preserve the original token for typed amounts before the generic
		// resolver strips signs, converts bases or rejects leading zeros.
		if field == "cost" && strings.HasPrefix(path, "models/") ||
			(field == "pricing" || field == "limits") && strings.HasPrefix(path, "apps/") {
			if yamlFloatRE.MatchString(n.Value) || yamlHexRE.MatchString(n.Value) || yamlOctalRE.MatchString(n.Value) {
				return json.Number(n.Value)
			}
		}
		v, err := plainYAMLScalar(n.Value)
		if err != nil {
			fail(path, "invalid number", "syntax")
		}
		return v
	}
	fail(path, "invalid YAML", "syntax")
	return nil
}

var yamlIntegerRE = regexp.MustCompile(`^[-+]?[0-9]+$`)
var yamlHexRE = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
var yamlOctalRE = regexp.MustCompile(`^0o[0-7]+$`)
var yamlFloatRE = regexp.MustCompile(`^[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][-+]?[0-9]+)?$`)
var yamlNonfiniteRE = regexp.MustCompile(`^(?:[-+]?\.(?:inf|Inf|INF)|\.nan|\.NaN|\.NAN)$`)

// Resolve the supported YAML 1.2 core scalars from their original token, not
// the parser's YAML 1.1 tag or machine-width conversion. The same rule handles
// authored values, mapping keys and strings requiring quotes during rendering.
func plainYAMLScalar(s string) (any, error) {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return nil, nil
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	}
	if yamlNonfiniteRE.MatchString(s) {
		return nil, errors.New("invalid number")
	}
	base, token := 0, s
	switch {
	case yamlIntegerRE.MatchString(s):
		base = 10
		token = strings.TrimPrefix(s, "+")
	case yamlHexRE.MatchString(s):
		base = 16
		token = s[2:]
	case yamlOctalRE.MatchString(s):
		base = 8
		token = s[2:]
	}
	if base != 0 {
		i := new(big.Int)
		if _, ok := i.SetString(token, base); !ok {
			return nil, errors.New("invalid number")
		}
		return json.Number(i.String()), nil
	}
	if yamlFloatRE.MatchString(s) {
		token = strings.TrimPrefix(s, "+")
		if strings.HasPrefix(token, ".") {
			token = "0" + token
		}
		if strings.HasPrefix(token, "-.") {
			token = "-0" + token[1:]
		}
		if i := strings.IndexAny(token, "eE"); i > 0 && token[i-1] == '.' {
			token = token[:i] + "0" + token[i:]
		}
		if strings.HasSuffix(token, ".") {
			token += "0"
		}
		if !jsonNumberRE.MatchString(token) {
			return nil, errors.New("invalid number")
		}
		return json.Number(token), nil
	}
	return s, nil
}

func validateSchema(value any, path string) error {
	return caught(func() {
		leaf := strings.Fields("description type title enum const default examples required dependentRequired minimum maximum exclusiveMinimum exclusiveMaximum multipleOf minLength maxLength pattern minItems maxItems uniqueItems minContains maxContains minProperties maxProperties readOnly writeOnly deprecated")
		mappings := strings.Fields("properties patternProperties $defs dependentSchemas")
		singles := strings.Fields("items additionalProperties contains propertyNames not if then else unevaluatedProperties unevaluatedItems")
		lists := strings.Fields("allOf anyOf oneOf prefixItems")
		numbers := strings.Fields("minimum maximum exclusiveMinimum exclusiveMaximum multipleOf minLength maxLength minItems maxItems minContains maxContains minProperties maxProperties")
		var check func(any, int) any
		check = func(v any, depth int) any {
			if depth > 16 {
				fail(path, "schema depth exceeded")
			}
			if _, ok := v.(bool); ok {
				return v
			}
			s := obj(v)
			if s == nil {
				fail(path, "invalid schema")
			}
			projection := maps.Clone(s)
			for k, item := range s {
				switch {
				case slices.Contains(leaf, k):
					if k == "pattern" {
						pattern, ok := item.(string)
						if !ok {
							fail(path, "pattern must be a Go regexp string")
						}
						if _, err := regexp.Compile(pattern); err != nil {
							fail(path, "pattern is not a valid Go regexp; repair unsupported or malformed syntax")
						}
					}
					if slices.Contains(numbers, k) {
						n, ok := item.(json.Number)
						if !ok {
							fail(path, "invalid schema constraints")
						}
						f, e := strconv.ParseFloat(string(n), 64)
						if e != nil && f != 0 {
							fail(path, "invalid schema constraints")
						}
						d, p, neg, ok := decimalParts(n)
						if !ok {
							fail(path, "invalid schema constraints")
						}
						whole := d == "0" || p.Sign() >= 0
						// Detached grammar-only projection avoids machine int overflow in the compiler.
						project := "0"
						if d != "0" {
							project = "1"
							if !whole {
								project = "0.5"
							}
							if neg {
								project = "-" + project
							}
						}
						projection[k] = json.Number(project)
					}
				case slices.Contains(mappings, k):
					m := obj(item)
					if m == nil {
						fail(path, "invalid schema mapping")
					}
					p := object{}
					for key, child := range m {
						if k == "patternProperties" {
							if _, err := regexp.Compile(key); err != nil {
								fail(path, "patternProperties key is not a valid Go regexp; repair unsupported or malformed syntax")
							}
						}
						p[key] = check(child, depth+1)
					}
					projection[k] = p
				case slices.Contains(singles, k):
					projection[k] = check(item, depth+1)
				case slices.Contains(lists, k):
					a, ok := item.([]any)
					if !ok {
						fail(path, "invalid schema collection")
					}
					p := []any{}
					for _, child := range a {
						p = append(p, check(child, depth+1))
					}
					projection[k] = p
				default:
					fail(path, "unsupported schema keyword")
				}
			}
			return projection
		}
		projection := check(value, 0)
		c := jsonschema.NewCompiler()
		c.DefaultDraft(jsonschema.Draft2020)
		if e := c.AddResource("https://schema.aimount.invalid/local", projection); e != nil {
			fail(path, "invalid schema constraints")
		}
		if _, e := c.Compile("https://schema.aimount.invalid/local"); e != nil {
			fail(path, "invalid schema constraints")
		}
	})
}
func endpoint(v any, path string) {
	text(v, 2048, path, true)
	s := str(v)
	u, e := url.Parse(s)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(s, "?#\\") || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		fail(path, "invalid public HTTPS endpoint")
	}
}
func reference(v any, path string) object {
	if s, ok := v.(string); ok {
		technical(s, path, false)
		return object{"slug": s}
	}
	m := strictObject(v, []string{"slug", "contract"}, []string{"slug"}, path)
	technical(m["slug"], path, false)
	if c, ok := m["contract"]; ok {
		technical(c, path, true)
	}
	return maps.Clone(m)
}

var periodRE = regexp.MustCompile(`^[1-9][0-9]{0,6}[smhd]$`)

// periodValid accepts a positive s/m/h/d Quota period of at most 30 days.
func periodValid(v any) bool {
	s, ok := v.(string)
	if !ok || !periodRE.MatchString(s) {
		return false
	}
	n, _ := strconv.ParseInt(s[:len(s)-1], 10, 64)
	return n*map[byte]int64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400}[s[len(s)-1]] <= 30*86400
}

var memoryLevels = []any{"none", "read", "read_write"}

// memoryLevel returns an authored Agent User Memory access level or fails.
func memoryLevel(v any, path, field string) any {
	if !slices.Contains(memoryLevels, v) {
		fail(path, field+": expected none, read or read_write")
	}
	return v
}

// resolve mirrors the API resolveDefault: explicit, then inherited if in set, then the sole key.
func resolve(explicit, inherited string, set []string) (string, bool) {
	switch {
	case explicit != "":
		return explicit, slices.Contains(set, explicit)
	case inherited != "" && slices.Contains(set, inherited):
		return inherited, true
	case len(set) == 1:
		return set[0], true
	}
	return "", false
}

// appSpec strictly parses authored App configuration into the
// Stack shape with name-only references. Local key membership and effective
// defaults are checked as in the API domain; Project resource existence,
// lifecycle and Plan Tool membership stay with the API planner.
func appSpec(v any, path string) object {
	at := func(v any, allowed, required, field string) object {
		if caught(func() { strictObject(v, strings.Fields(allowed), strings.Fields(required), path) }) != nil {
			fail(path, field+": invalid or unknown fields")
		}
		return obj(v)
	}
	name := func(v any, field string) string {
		n, ok := v.(string)
		if !ok || !nameRE.MatchString(n) {
			fail(path, field+": expected a technical name")
		}
		return n
	}
	dict := func(v any, field string) object {
		m := obj(v)
		if m == nil || len(m) > 100 {
			fail(path, field+": expected a mapping of at most 100 local keys")
		}
		for k := range m {
			if !nameRE.MatchString(k) {
				fail(path, field+": invalid local key")
			}
		}
		return m
	}
	// set returns sorted unique names; local keys must be in known, references are checked by the API.
	set := func(v any, field string, minimum, maximum int, known []string, local bool) []string {
		a, ok := v.([]any)
		if !ok || len(a) < minimum || len(a) > maximum {
			fail(path, field+": expected "+strconv.Itoa(minimum)+" to "+strconv.Itoa(maximum)+" items")
		}
		names := []string{}
		for _, x := range a {
			n := name(x, field)
			if slices.Contains(names, n) {
				fail(path, field+": duplicate "+n)
			}
			if local && !slices.Contains(known, n) {
				fail(path, field+": unknown local key "+n)
			}
			names = append(names, n)
		}
		sort.Strings(names)
		return names
	}
	// wired converts names to the []any form export validation reads.
	wired := func(names []string) []any {
		out := []any{}
		for _, n := range names {
			out = append(out, n)
		}
		return out
	}
	refs := func(v any, field string, maximum int) []any {
		out := []any{}
		for _, n := range set(v, field, 0, maximum, nil, false) {
			out = append(out, object{"slug": n})
		}
		return out
	}
	var models object
	member := func(v any, field string, known []string) string {
		n := name(v, field)
		if !slices.Contains(known, n) {
			if _, model := models[n]; model && strings.HasSuffix(field, ".default_model") && field != "spec.default_model" {
				fail(path, field+": "+n+" is not in the local Agent's models")
			}
			fail(path, field+": unknown local key "+n)
		}
		return n
	}
	localBindings := func(v any, kind string) object {
		field := "spec." + kind + "s"
		entries, ok := v.([]any)
		if !ok || len(entries) > 100 {
			fail(path, field+": expected a list of at most 100 bindings")
		}
		out := object{}
		for i, raw := range entries {
			item := obj(raw)
			if item == nil {
				fail(path, field+": expected a binding object")
			}
			local := name(item[kind], fmt.Sprintf("%s[%d].%s", field, i, kind))
			if as, present := item["as"]; present {
				local = name(as, fmt.Sprintf("%s[%d].as", field, i))
			}
			if _, exists := out[local]; exists {
				fail(path, field+": duplicate local name "+local)
			}
			binding := maps.Clone(item)
			delete(binding, "as")
			out[local] = binding
		}
		return out
	}
	s := at(v, "name models default_model compaction agents quotas default_plan plans tool_endpoint max_concurrent_runs", "name models agents", "spec")
	display(s, "name", path)
	out := object{"name": s["name"]}
	if v, ok := s["max_concurrent_runs"]; ok {
		if _, valid := exactInt(v, maxSafe, 1); !valid {
			fail(path, "spec.max_concurrent_runs: expected a positive integer")
		}
		out["max_concurrent_runs"] = v
	}
	models = localBindings(s["models"], "model")
	modelKeys := slices.Sorted(maps.Keys(models))
	bindings := object{}
	for _, k := range modelKeys {
		f := "spec.models." + k
		b := at(models[k], "model pricing effort", "model", f)
		binding := object{"model": object{"slug": name(b["model"], f+".model")}}
		readRates(b, binding, "pricing", path, false)
		readEffort(b, binding, false, path, false)
		bindings[k] = binding
	}
	out["models"] = bindings
	// Summary-only Models need an App binding, not ordinary Agent access.
	compaction := func(from, to object, field string) {
		v, ok := from["compaction"]
		if !ok {
			return
		}
		policy := at(v, "model effort", "", field)
		if len(policy) == 0 {
			fail(path, field+": expected model, effort or both")
		}
		if model, ok := policy["model"]; ok {
			member(model, field+".model", modelKeys)
		}
		if level, ok := policy["effort"]; ok && !slices.Contains(effortLevels, str(level)) {
			fail(path, field+".effort: expected a native level")
		}
		to["compaction"] = policy
	}
	compaction(s, out, "spec.compaction")
	explicit := ""
	if v, ok := s["default_model"]; ok {
		explicit = member(v, "spec.default_model", modelKeys)
		out["default_model"] = explicit
	}
	appDefault, valid := resolve(explicit, "", modelKeys)
	if !valid && len(modelKeys) >= 2 {
		fail(path, "spec.default_model: required with two or more Models")
	}
	agents := localBindings(s["agents"], "agent")
	agentKeys := slices.Sorted(maps.Keys(agents))
	ceilings := map[string][]string{}
	defaults := map[string]string{}
	locals := object{}
	for _, k := range agentKeys {
		v := agents[k]
		f := "spec.agents." + k
		a := at(v, "agent models default_model compaction storages memory max_steps", "agent", f)
		local := object{"agent": object{"slug": name(a["agent"], f+".agent")}}
		compaction(a, local, f+".compaction")
		if v, ok := a["max_steps"]; ok {
			if _, valid := exactInt(v, 100, 1); !valid {
				fail(path, f+".max_steps: expected an integer from 1 to 100")
			}
			local["max_steps"] = v
		}
		ceilings[k] = modelKeys
		if v, ok := a["models"]; ok {
			ceilings[k] = set(v, f+".models", 1, 100, modelKeys, true)
			local["models"] = wired(ceilings[k])
		}
		if len(ceilings[k]) == 0 {
			fail(path, f+": requires at least one App Model")
		}
		explicit := ""
		if v, ok := a["default_model"]; ok {
			explicit = member(v, f+".default_model", ceilings[k])
			local["default_model"] = explicit
		}
		d, valid := resolve(explicit, appDefault, ceilings[k])
		if !valid {
			fail(path, f+".default_model: required because spec.default_model is not in this local Agent's models")
		}
		defaults[k] = d
		if v, ok := a["storages"]; ok {
			local["storages"] = refs(v, f+".storages", 32)
		}
		if v, ok := a["memory"]; ok {
			local["memory"] = memoryLevel(v, path, f+".memory")
		}
		locals[k] = local
	}
	out["agents"] = locals
	quotas := object{}
	if v, ok := s["quotas"]; ok {
		for k, raw := range dict(v, "spec.quotas") {
			f := "spec.quotas." + k
			q := strictObject(raw, quotaFields, []string{"metric", "period"}, path)
			validateQuota(q, path, f)
			if agents, ok := q["agents"]; ok {
				q["agents"] = wired(set(agents, f+".agents", 1, 100, agentKeys, true))
			}
			quotas[k] = q
		}
		out["quotas"] = quotas
	}
	plans := object{}
	if v, ok := s["plans"]; ok {
		plans = dict(v, "spec.plans")
		result := object{}
		for _, pk := range slices.Sorted(maps.Keys(plans)) {
			pv := plans[pk]
			f := "spec.plans." + pk
			p := at(pv, "name agents models limits", "", f)
			plan := object{}
			if v, ok := p["name"]; ok {
				display(p, "name", path)
				plan["name"] = v
			}
			if v, ok := p["models"]; ok {
				rules := dict(v, f+".models")
				for k, raw := range rules {
					member(k, f+".models", modelKeys)
					rule := at(raw, "effort", "", f+".models."+k)
					readEffort(rule, rule, false, path, false)
				}
				plan["models"] = rules
			}
			if v, ok := p["agents"]; ok {
				rules := object{}
				given := dict(v, f+".agents")
				for _, ak := range slices.Sorted(maps.Keys(given)) {
					rv := given[ak]
					rf := f + ".agents." + ak
					ceiling, ok := ceilings[ak]
					if !ok {
						fail(path, rf+": unknown local Agent key")
					}
					r := at(rv, "input models default_model tools memory", "", rf)
					rule := object{}
					if v, ok := r["input"]; ok {
						if _, ok := v.(bool); !ok {
							fail(path, rf+".input: expected boolean")
						}
						rule["input"] = v
					}
					effective := ceiling
					if v, ok := r["models"]; ok {
						effective = set(at(v, "allowed", "allowed", rf+".models")["allowed"], rf+".models.allowed", 1, 100, ceiling, true)
						rule["models"] = object{"allowed": wired(effective)}
					}
					explicit := ""
					if v, ok := r["default_model"]; ok {
						explicit = member(v, rf+".default_model", ceiling)
						rule["default_model"] = explicit
					}
					_, valid := resolve(explicit, defaults[ak], effective)
					// An excluded inherited default needs an explicit replacement, not the sole allowed key.
					if explicit == "" && !slices.Contains(effective, defaults[ak]) {
						valid = false
					}
					if !valid && r["input"] != false {
						if explicit != "" {
							fail(path, rf+".default_model: "+explicit+" is not in models.allowed")
						}
						fail(path, rf+".default_model: required because inherited default "+defaults[ak]+" is not in models.allowed")
					}
					if v, ok := r["tools"]; ok {
						rule["tools"] = object{"allowed": refs(at(v, "allowed", "allowed", rf+".tools")["allowed"], rf+".tools.allowed", 100)}
					}
					if v, ok := r["memory"]; ok {
						rule["memory"] = memoryLevel(v, path, rf+".memory")
					}
					rules[ak] = rule
				}
				plan["agents"] = rules
			}
			if v, ok := p["limits"]; ok {
				plan["limits"] = planLimits(v, quotas, path, f+".limits", false)
			}
			result[pk] = plan
		}
		out["plans"] = result
	}
	if v, ok := s["default_plan"]; ok {
		out["default_plan"] = member(v, "spec.default_plan", slices.Collect(maps.Keys(plans)))
	} else if len(plans) >= 2 {
		fail(path, "spec.default_plan: required with two or more Plans")
	}
	if v, ok := s["tool_endpoint"]; ok {
		e := at(v, "url var", "", "spec.tool_endpoint")
		if len(e) != 1 {
			fail(path, "spec.tool_endpoint: expected exactly one of url or var")
		}
		if u, ok := e["url"]; ok {
			if caught(func() { endpoint(u, path) }) != nil {
				fail(path, "spec.tool_endpoint.url: expected an HTTPS URL without credentials, query or fragment")
			}
			out["tool_endpoint"] = object{"url": u, "url_source": "value"}
		} else {
			if !envRE.MatchString(str(e["var"])) {
				fail(path, "spec.tool_endpoint.var: invalid environment locator")
			}
			// The CLI resolves the URL from the environment; without it the API keeps the saved URL.
			out["tool_endpoint"] = object{"url_source": "env"}
		}
	}
	if len(wire(out)) > 256<<10 {
		fail(path, "configuration exceeds 256 KiB", "invariant")
	}
	return out
}
func addressField(kind string) string {
	if kind == "tool_contract" {
		return "name"
	}
	return "slug"
}

func envelope(raw, kind, path string) object {
	m, e := parseYAML(raw, path)
	if e != nil {
		panic(e)
	}
	address := addressField(kind)
	strictObject(m, []string{"version", "kind", address, "archived", "spec"}, []string{"version", "kind", address, "spec"}, path)
	if !numberIs(m["version"], 1) || m["kind"] != kind {
		fail(path, "wrong version or kind")
	}
	technical(m[address], path, kind == "tool_contract")
	if v, ok := m["archived"]; ok {
		if kind == "tool_contract" {
			fail(path, "nested archived unsupported")
		}
		boolean(v, path)
	}
	return m
}
func entries(path string) []string {
	es, e := os.ReadDir(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		fail(path, "unreadable directory", "discovery")
	}
	ss := []string{}
	for _, v := range es {
		ss = append(ss, v.Name())
	}
	return ss
}
func safeText(root, path string) string {
	actual, e := filepath.EvalSymlinks(path)
	if e != nil {
		fail(path, "unreadable UTF-8 file", "discovery")
	}
	rel, e := filepath.Rel(root, actual)
	if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		fail(path, "file escapes root", "discovery")
	}
	st, e := os.Stat(actual)
	if e != nil || !st.Mode().IsRegular() || st.Size() > 256<<10 {
		fail(path, "invalid resource file", "discovery")
	}
	b, e := os.ReadFile(actual)
	if e != nil || !utf8.Valid(b) {
		fail(path, "unreadable UTF-8 file", "discovery")
	}
	return string(b)
}

// A managed instruction has no YAML kind.
type managedFile struct{ path, kind string }
type packageFiles struct {
	folder           string
	children, nested []string
}
type inventory struct {
	managed       []managedFile
	models        []string
	apps          []string
	tools, agents []packageFiles
}

// Status checks definition names only. Validation and secret resolution belong to plan/apply.
func stackPresent(root string) (bool, error) {
	if _, err := os.Stat(root); err != nil {
		return false, err
	}
	var files inventory
	if err := caught(func() { files = discover(root) }); err != nil {
		return false, err
	}
	for _, file := range files.managed {
		if file.kind != "" && file.kind != "tool_contract" {
			return true, nil
		}
	}
	return false, nil
}

func discover(root string) inventory {
	var i inventory
	var instructions []managedFile
	for _, f := range entries(filepath.Join(root, "apps")) {
		if strings.HasSuffix(f, ".yaml") {
			i.apps = append(i.apps, f)
			i.managed = append(i.managed, managedFile{"apps/" + f, "app"})
		}
	}
	for _, f := range entries(filepath.Join(root, "models")) {
		if strings.HasSuffix(f, ".yaml") {
			i.models = append(i.models, f)
			i.managed = append(i.managed, managedFile{"models/" + f, "model"})
		}
	}
	for _, dir := range []string{"tools", "agents"} {
		parent := strings.TrimSuffix(dir, "s")
		for _, folder := range entries(filepath.Join(root, dir)) {
			p := filepath.Join(root, dir, folder)
			st, e := os.Stat(p)
			if e != nil {
				fail(p, "unreadable directory", "discovery")
			}
			if !st.IsDir() {
				continue
			}
			children := entries(p)
			files := []string{}
			if slices.Contains(children, parent+".yaml") {
				rel := dir + "/" + folder + "/" + parent + ".yaml"
				i.managed = append(i.managed, managedFile{rel, parent})
			}
			if dir == "agents" {
				if slices.Contains(children, "policies") {
					fail("agents/"+folder+"/policies", "Agent Policies are unsupported; remove this directory and declare Plans in apps/*.yaml", "discovery")
				}
				if slices.Contains(children, "instruction.md") {
					instructions = append(instructions, managedFile{path: dir + "/" + folder + "/instruction.md"})
				}
			} else {
				for _, f := range entries(filepath.Join(p, "contracts")) {
					if strings.HasSuffix(f, ".yaml") {
						files = append(files, f)
						rel := dir + "/" + folder + "/contracts/" + f
						i.managed = append(i.managed, managedFile{rel, "tool_contract"})
					}
				}
			}
			pf := packageFiles{folder, children, files}
			if dir == "tools" {
				i.tools = append(i.tools, pf)
			} else {
				i.agents = append(i.agents, pf)
			}
		}
	}
	i.managed = append(i.managed, instructions...)
	return i
}
func (snapshot *pullSnapshot) inspectDefinition(root string, d managedFile, data []byte) error {
	if len(data) > 256<<10 {
		return &FileError{Diagnostic{"invalid_resource_file", "discovery", filepath.Join(root, d.path), "invalid resource file"}}
	}
	if !utf8.Valid(data) {
		return &FileError{Diagnostic{"invalid_utf8", "discovery", filepath.Join(root, d.path), "unreadable UTF-8 file"}}
	}
	doc, err := parseYAML(string(data), d.path)
	if err != nil {
		return err
	}
	if addressField(d.kind) == "slug" {
		_, oldAddress := doc["name"]
		_, oldLabel := obj(doc["spec"])["display_name"]
		if oldAddress || oldLabel {
			snapshot.legacyPath = d.path
			return nil
		}
	}
	slug := str(doc["slug"])
	if !nameRE.MatchString(slug) {
		return nil
	}
	switch doc["kind"] {
	case "model":
		for _, n := range objects(obj(doc["spec"])["connections"]) {
			loc := str(obj(obj(n["credentials"])["api_key"])["var"])
			if nameRE.MatchString(str(n["slug"])) && envRE.MatchString(loc) {
				snapshot.locators["model/"+slug+"/"+str(n["slug"])+"/key"] = loc
			}
		}
	case "app":
		if loc := str(obj(obj(doc["spec"])["tool_endpoint"])["var"]); envRE.MatchString(loc) {
			snapshot.locators["app/"+slug+"/tool_endpoint/url"] = loc
		}
	}
	return nil
}

type stackInput struct {
	connection      object
	parent          object
	target, locator string
	url             object
}

var portableConnectionFields = strings.Fields("slug name enabled route_weight provider model api base_url thinking output_token_parameter cost credentials")
var modelLimitFields = strings.Fields("context_window_tokens max_output_tokens min_output_tokens")
var modalityFields = []string{"input_modalities", "output_modalities"}

func validModalities(inputs []any, output any) bool {
	seen := map[string]bool{}
	for _, v := range inputs {
		value := str(v)
		if !slices.Contains([]string{"text", "image", "file"}, value) || seen[value] {
			return false
		}
		seen[value] = true
	}
	outputs := list(output)
	return seen["text"] && len(outputs) == 1 && outputs[0] == "text"
}

// These optional settings are only defined for compatible Chat Completions.
func invalidConnectionOption(n object) string {
	compatibleChat := n["provider"] == "openai_compatible" && n["api"] == "chat_completions"
	if v, ok := n["thinking"]; ok && (!compatibleChat || v != "disabled") {
		return "thinking"
	}
	if v, ok := n["output_token_parameter"]; ok && (!compatibleChat || v != "max_tokens") {
		return "output_token_parameter"
	}
	return ""
}

func load(root string, env map[string]string, pull bool) (g graph, err error) {
	g = emptyGraph()
	actual, e := filepath.EvalSymlinks(root)
	if e != nil {
		return g, errors.New("unreadable root")
	}
	root = actual
	boundaryErr := caught(func() {
		if !pull && slices.Contains(entries(root), "project.yaml") {
			fail("project.yaml", "unsupported Project declaration")
		}
		inv := discover(root)
		parsed := map[string]object{}
		var errs []error

		for _, d := range inv.managed {
			if d.kind != "" {
				collect(&errs, func() { parsed[d.path] = envelope(safeText(root, filepath.Join(root, d.path)), d.kind, d.path) })
			}
		}
		if len(errs) > 0 {
			err = &fileErrors{errs}
			return
		}
		seen := map[string]bool{}
		parent := func(doc object, kind, path string) object {
			slug := str(doc["slug"])
			if seen[kind+":"+slug] {
				fail(path, "duplicate definition", "identity")
			}
			seen[kind+":"+slug] = true
			archived := any(false)
			if v, ok := doc["archived"]; ok {
				archived = v
			}
			if obj(doc["spec"]) == nil {
				fail(path, "invalid or unknown fields")
			}
			return object{"slug": slug, "archived": archived, "spec": maps.Clone(obj(doc["spec"]))}
		}
		for _, f := range inv.models {
			collect(&errs, func() {
				path := "models/" + f
				m := parent(parsed[path], "model", path)
				s := strictObject(m["spec"], strings.Fields("name description limits capabilities cost effort connections"), strings.Fields("name limits capabilities connections"), path)
				display(s, "name", path)
				readRates(s, s, "cost", path, false)
				readEffort(s, s, true, path, false)
				limits := strictObject(s["limits"], modelLimitFields, strings.Fields("context_window_tokens max_output_tokens"), path)
				contextN := positive(limits["context_window_tokens"], path, maxSafe)
				outputN := positive(limits["max_output_tokens"], path, maxSafe)
				if outputN > contextN {
					fail(path, "output exceeds context")
				}
				limits["context_window_tokens"] = contextN
				limits["max_output_tokens"] = outputN
				if min, ok := limits["min_output_tokens"]; ok {
					limits["min_output_tokens"] = positive(min, path, outputN)
				}
				caps := strictObject(s["capabilities"], modalityFields, modalityFields, path)
				inputs := collection(caps["input_modalities"], path, 1)
				if !validModalities(inputs, caps["output_modalities"]) {
					fail(path, "invalid capabilities")
				}
				names := map[string]bool{}
				connections := []any{}
				enabled := false
				for _, v := range collection(s["connections"], path, 1) {
					n := strictObject(v, portableConnectionFields, strings.Fields("slug name provider model credentials"), path)
					technical(n["slug"], path, false)
					display(n, "name", path)
					text(n["model"], 256, path, true)
					name := str(n["slug"])
					if names[name] {
						fail(path, "duplicate Connection")
					}
					names[name] = true
					out := maps.Clone(n)
					readRates(n, out, "cost", path, false)
					if s["effort"] != nil && n["thinking"] == "disabled" {
						fail(path, "Model effort conflicts with disabled Connection thinking")
					}
					if _, ok := out["enabled"]; !ok {
						out["enabled"] = true
					}
					if _, ok := out["route_weight"]; !ok {
						out["route_weight"] = 1
					}
					boolean(out["enabled"], path)
					enabled = enabled || out["enabled"] == true
					out["route_weight"] = positive(out["route_weight"], path, maxSafe)
					cr := strictObject(n["credentials"], []string{"api_key", "none"}, nil, path)
					if len(cr) != 1 {
						fail(path, "one credential mode required")
					}
					if v, ok := cr["api_key"]; ok {
						c := strictObject(v, []string{"var"}, []string{"var"}, path)
						loc := envName(c["var"], path)
						g.inputs = append(g.inputs, stackInput{parent: m, target: name, locator: loc, connection: out})
						out["credentials"] = object{"mode": "api_key"}
					} else {
						strictObject(cr["none"], nil, nil, path)
						out["credentials"] = object{"mode": "none"}
					}
					switch n["provider"] {
					case "openai":
						if n["api"] != nil || n["base_url"] != nil || obj(out["credentials"])["mode"] != "api_key" {
							fail(path, "invalid OpenAI route")
						}
					case "openai_compatible":
						if !slices.Contains([]string{"responses", "chat_completions"}, str(n["api"])) {
							fail(path, "explicit compatible API required")
						}
						endpoint(n["base_url"], path)
					default:
						fail(path, "unsupported provider")
					}
					if field := invalidConnectionOption(n); field != "" {
						fail(path, "invalid Connection "+field)
					}
					connections = append(connections, out)
				}
				if !enabled {
					fail(path, "enabled Connection required")
				}
				sortConnections(connections)
				s["connections"] = connections
				g.Models = append(g.Models, m)
			})
		}
		for _, p := range inv.tools {
			collect(&errs, func() {
				if !slices.Contains(p.children, "tool.yaml") {
					if len(p.nested) > 0 {
						fail("tools/"+p.folder, "orphan Contracts", "discovery")
					}
					return
				}
				path := "tools/" + p.folder + "/tool.yaml"
				t := parent(parsed[path], "tool", path)
				s := strictObject(t["spec"], strings.Fields("name description enabled current_contract"), strings.Fields("name current_contract"), path)
				display(s, "name", path)
				if _, ok := s["enabled"]; !ok {
					s["enabled"] = true
				}
				boolean(s["enabled"], path)
				technical(s["current_contract"], path, true)
				contracts := []any{}
				names := map[string]bool{}
				for _, f := range p.nested {
					cp := "tools/" + p.folder + "/contracts/" + f
					doc := parsed[cp]
					c := strictObject(doc["spec"], strings.Fields("description type input_schema output_schema webhook"), strings.Fields("description type input_schema output_schema"), cp)
					text(c["description"], 16384, cp, true)
					name := str(doc["name"])
					if names[name] {
						fail(cp, "duplicate Contract")
					}
					names[name] = true
					input := obj(c["input_schema"])
					if input == nil || input["type"] != "object" || input["additionalProperties"] != false || obj(c["output_schema"]) == nil {
						fail(cp, "invalid Tool schema")
					}
					for _, v := range []any{c["input_schema"], c["output_schema"]} {
						if e := validateSchema(v, cp); e != nil {
							panic(e)
						}
					}
					switch c["type"] {
					case "client":
						if c["webhook"] != nil {
							fail(cp, "client webhook unsupported")
						}
					case "server_webhook":
						// The App tool_endpoint is the destination; a Contract has none.
						w := object{}
						if v, ok := c["webhook"]; ok {
							w = strictObject(v, strings.Fields("timeout_seconds invocation_name"), nil, cp)
						}
						out := object{"timeout_seconds": int64(10)}
						if v, ok := w["timeout_seconds"]; ok {
							out["timeout_seconds"] = positive(v, cp, 30)
						}
						if v, ok := w["invocation_name"]; ok {
							technical(v, cp, false)
							out["invocation_name"] = v
						}
						c["webhook"] = out
					default:
						fail(cp, "unsupported Contract type")
					}
					out := maps.Clone(c)
					out["name"] = name
					contracts = append(contracts, out)
				}
				collection(contracts, path, 1)
				s["contracts"] = contracts
				if len(wire(s)) > 256<<10 {
					fail(path, "configuration exceeds 256 KiB", "invariant")
				}
				if !names[str(s["current_contract"])] {
					fail(path, "missing current Contract", "reference")
				}
				g.Tools = append(g.Tools, t)
			})
		}
		for _, p := range inv.agents {
			collect(&errs, func() {
				if !slices.Contains(p.children, "agent.yaml") {
					if slices.Contains(p.children, "instruction.md") {
						fail("agents/"+p.folder, "orphan Agent files", "discovery")
					}
					return
				}
				path := "agents/" + p.folder + "/agent.yaml"
				a := parent(parsed[path], "agent", path)
				if _, ok := obj(a["spec"])["models"]; ok {
					fail(path, "spec.models is unsupported; select Models in App local Agents")
				}
				s := strictObject(a["spec"], strings.Fields("name description tools"), strings.Fields("name tools"), path)
				display(s, "name", path)
				refs := []any{}
				seen := map[string]bool{}
				for _, v := range collection(s["tools"], path, 0) {
					r := reference(v, path)
					slug := str(r["slug"])
					if seen[slug] {
						fail(path, "duplicate reference")
					}
					seen[slug] = true
					refs = append(refs, r)
				}
				s["tools"] = refs
				ip := "agents/" + p.folder + "/instruction.md"
				instruction := safeText(root, filepath.Join(root, ip))
				text(instruction, 128<<10, ip, true)
				s["instruction"] = instruction
				if len(wire(s)) > 256<<10 {
					fail(path, "configuration exceeds 256 KiB", "invariant")
				}
				g.Agents = append(g.Agents, a)
			})
		}
		for _, f := range inv.apps {
			collect(&errs, func() {
				path := "apps/" + f
				a := parent(parsed[path], "app", path)
				a["spec"] = appSpec(a["spec"], path)
				if loc, ok := obj(obj(parsed[path]["spec"])["tool_endpoint"])["var"]; ok {
					g.inputs = append(g.inputs, stackInput{parent: a, locator: str(loc), url: obj(obj(a["spec"])["tool_endpoint"])})
				}
				g.Apps = append(g.Apps, a)
			})
		}
		if len(errs) > 0 {
			err = &fileErrors{errs}
			return
		}
		if !pull && len(g.Models)+len(g.Tools)+len(g.Agents)+len(g.Apps) == 0 {
			fail(root, "no resource definitions", "discovery")
		}
		for _, group := range [][]object{g.Models, g.Tools, g.Agents, g.Apps} {
			sort.Slice(group, func(i, j int) bool { return str(group[i]["slug"]) < str(group[j]["slug"]) })
		}
		checkInputDestinations(g.inputs)
		if !pull {
			for _, p := range g.inputs {
				if p.url == nil {
					continue
				}
				if value, ok := env[p.locator]; ok {
					endpoint(value, p.locator)
					p.url["url"] = value
				}
			}
		}
		for _, m := range g.Models {
			if len(wire(m["spec"])) > 256<<10 {
				fail("models/"+str(m["slug"]), "configuration exceeds 256 KiB", "invariant")
			}
		}
		if len(wire(g)) > 16<<20 {
			fail(root, "Stack exceeds request limit", "invariant")
		}
	})
	if boundaryErr != nil {
		err = boundaryErr
	}
	return
}
func sortConnections(a []any) {
	sort.Slice(a, func(i, j int) bool { return str(obj(a[i])["slug"]) < str(obj(a[j])["slug"]) })
}

// keyed is a rendered local-key dictionary: always sorted, never field-ordered.
type keyed map[string]any

// YAML values retain exact schema tokens and canonical domain field order.
func yamlNode(v any) *yaml.Node {
	switch x := v.(type) {
	case keyed:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range slices.Sorted(maps.Keys(x)) {
			n.Content = append(n.Content, yamlNode(k), yamlNode(x[k]))
		}
		return n
	case object:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range orderedKeys(x) {
			n.Content = append(n.Content, yamlNode(k), yamlNode(x[k]))
		}
		return n
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, v := range x {
			n.Content = append(n.Content, yamlNode(v))
		}
		return n
	case json.Number:
		// The raw token determines its implicit YAML 1.2 type. Supplying an int
		// tag makes the encoder emit !!int when its legacy resolver overflows.
		return &yaml.Node{Kind: yaml.ScalarNode, Value: string(x)}
	case int:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(x)}
	case int64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(x, 10)}
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(x)}
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	case string:
		n := &yaml.Node{}
		n.SetString(x)
		v, err := plainYAMLScalar(x)
		if _, stringValue := v.(string); err != nil || !stringValue {
			n.Style = yaml.DoubleQuotedStyle
		}
		return n
	}
	fail("export", "invalid exported resource", "remote")
	return nil
}
func orderedKeys(m object) []string {
	order := []string{}
	switch {
	case m["kind"] != nil && m["spec"] != nil:
		order = strings.Fields("version kind slug name archived spec")
	case m["capabilities"] != nil:
		order = strings.Fields("name description limits capabilities cost effort connections")
	case m["provider"] != nil:
		order = portableConnectionFields
	case m["context_window_tokens"] != nil:
		order = modelLimitFields
	case m["input_modalities"] != nil:
		order = modalityFields
	case m["current_contract"] != nil:
		order = strings.Fields("name description enabled current_contract")
	case m["input_schema"] != nil:
		order = strings.Fields("description type input_schema output_schema webhook")
	case m["timeout_seconds"] != nil:
		order = strings.Fields("timeout_seconds invocation_name")
	case list(m["models"]) != nil && list(m["agents"]) != nil:
		order = strings.Fields("name max_concurrent_runs models default_model compaction agents quotas default_plan plans tool_endpoint")
	case m["agent"] != nil:
		order = strings.Fields("agent as max_steps models default_model compaction storages memory")
	case m["model"] != nil:
		order = strings.Fields("model as pricing effort")
	case m["metric"] != nil:
		order = quotaFields
	case m["output"] != nil:
		order = rateFields
	case m["agents"] != nil || m["limits"] != nil || m["name"] != nil && m["models"] != nil:
		order = strings.Fields("name agents models limits")
	case m["name"] != nil && m["tools"] != nil:
		order = strings.Fields("name description tools")
	case m["input"] != nil || m["models"] != nil || m["default_model"] != nil || m["tools"] != nil:
		order = strings.Fields("input models default_model tools memory")
	case m["contract"] != nil && m["slug"] != nil:
		order = []string{"slug", "contract"}
	}
	out := []string{}
	for _, k := range order {
		if _, ok := m[k]; ok {
			out = append(out, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}
func yamlString(v any) string {
	var b bytes.Buffer
	e := yaml.NewEncoder(&b)
	e.SetIndent(2)
	e.DefaultSeqIndent()
	if err := e.Encode(yamlNode(v)); err != nil {
		fail("export", "invalid exported resource", "remote")
	}
	e.Close()
	return strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(b.String(), "\r\n", "\n"), "\r", "\n"), "\n") + "\n"
}

// Reserve even custom names before generating defaults for other targets.
func pullLocator(locs map[string]string) func(kind, parent, target, purpose string) string {
	used := make(map[string]bool, len(locs))
	for _, name := range locs {
		used[name] = true
	}
	return func(kind, parent, target, purpose string) string {
		if v, ok := locs[kind+"/"+parent+"/"+target+"/"+purpose]; ok {
			return v
		}
		base := "AIMOUNT_" + strings.ToUpper(kind) + "_" + strconv.Itoa(len(parent)) + "_" + strings.ToUpper(parent) + "_" + strconv.Itoa(len(target)) + "_" + strings.ToUpper(target) + "_" + strings.ToUpper(purpose)
		name := base
		// Generated bases are length-delimited; only a preserved name can collide.
		for i := 2; used[name]; i++ {
			name = base + "_" + strconv.Itoa(i)
		}
		return name
	}
}
func authored(kind, address string, archived any, s object) object {
	m := object{"version": 1, "kind": kind, addressField(kind): address, "spec": s}
	if archived == true {
		m["archived"] = true
	}
	return m
}
func render(g graph, locs map[string]string) (files map[string]string, err error) {
	files = map[string]string{}
	locator := pullLocator(locs)
	err = caught(func() {
		for _, a := range g.Apps {
			slug := str(a["slug"])
			technical(slug, "export", false)
			files["apps/"+slug+".yaml"] = yamlString(authored("app", slug, a["archived"], authoredApp(slug, obj(a["spec"]), locator)))
		}
		for _, m := range g.Models {
			slug := str(m["slug"])
			technical(slug, "export", false)
			s := obj(m["spec"])
			out := fields(s, "name", "description", "cost", "effort")
			out["limits"] = fields(obj(s["limits"]), modelLimitFields...)
			out["capabilities"] = fields(obj(s["capabilities"]), modalityFields...)
			connections := []any{}
			for _, n := range objects(s["connections"]) {
				v := fields(n, portableConnectionFields...)
				if obj(n["credentials"])["mode"] == "api_key" {
					v["credentials"] = object{"api_key": object{"var": locator("model", slug, str(n["slug"]), "key")}}
				} else {
					v["credentials"] = object{"none": object{}}
				}
				connections = append(connections, v)
			}
			out["connections"] = connections
			files["models/"+slug+".yaml"] = yamlString(authored("model", slug, m["archived"], out))
		}
		for _, t := range g.Tools {
			slug := str(t["slug"])
			technical(slug, "export", false)
			s := obj(t["spec"])
			files["tools/"+slug+"/tool.yaml"] = yamlString(authored("tool", slug, t["archived"], fields(s, "name", "description", "enabled", "current_contract")))
			for _, c := range objects(s["contracts"]) {
				cn := str(c["name"])
				technical(cn, "export", true)
				out := fields(c, "description", "type", "input_schema", "output_schema")
				if w := obj(c["webhook"]); w != nil {
					out["webhook"] = fields(w, "timeout_seconds", "invocation_name")
				}
				files["tools/"+slug+"/contracts/"+cn+".yaml"] = yamlString(authored("tool_contract", cn, false, out))
			}
		}
		for _, a := range g.Agents {
			slug := str(a["slug"])
			technical(slug, "export", false)
			s := obj(a["spec"])
			out := fields(s, "name", "description")
			tools := []any{}
			for _, r := range objects(s["tools"]) {
				if r["contract"] != nil {
					tools = append(tools, fields(r, "slug", "contract"))
				} else {
					tools = append(tools, r["slug"])
				}
			}
			out["tools"] = tools
			files["agents/"+slug+"/agent.yaml"] = yamlString(authored("agent", slug, a["archived"], out))
			instruction, ok := s["instruction"].(string)
			if !ok {
				fail("export", "invalid instruction", "remote")
			}
			files["agents/"+slug+"/instruction.md"] = strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(instruction, "\r\n", "\n"), "\r", "\n"), "\n") + "\n"
		}
	})
	return
}

// authoredApp renders references as scalar slugs; omitted optional fields stay omitted.
// An env tool endpoint has no exported URL and renders its local or derived locator.
func authoredApp(slug string, s object, locator func(string, string, string, string) string) object {
	slugs := func(v any) []any {
		out := []any{}
		for _, r := range objects(v) {
			out = append(out, r["slug"])
		}
		return out
	}
	out := fields(s, "name", "default_model", "compaction", "default_plan", "max_concurrent_runs")
	if v, ok := s["quotas"]; ok {
		out["quotas"] = keyed(obj(v))
	}
	for _, kind := range []string{"model", "agent"} {
		refs := obj(s[kind+"s"])
		entries := make([]any, 0, len(refs))
		for _, k := range slices.Sorted(maps.Keys(refs)) {
			ref := obj(refs[k])
			slug := str(obj(ref[kind])["slug"])
			local := fields(ref, "models", "default_model", "compaction", "memory", "pricing", "effort", "max_steps")
			local[kind] = slug
			if k != slug {
				local["as"] = k
			}
			if v, ok := ref["storages"]; ok {
				local["storages"] = slugs(v)
			}
			entries = append(entries, local)
		}
		out[kind+"s"] = entries
	}
	if v, ok := s["plans"]; ok {
		plans := keyed{}
		for k, v := range obj(v) {
			p := obj(v)
			plan := fields(p, "name")
			for _, field := range []string{"limits", "models"} {
				if v, ok := p[field]; ok {
					plan[field] = keyed(obj(v))
				}
			}
			if v, ok := p["agents"]; ok {
				rules := keyed{}
				for k, v := range obj(v) {
					r := obj(v)
					rule := fields(r, "input", "models", "default_model", "memory")
					if v, ok := r["tools"]; ok {
						rule["tools"] = object{"allowed": slugs(obj(v)["allowed"])}
					}
					rules[k] = rule
				}
				plan["agents"] = rules
			}
			plans[k] = plan
		}
		out["plans"] = plans
	}
	if e := obj(s["tool_endpoint"]); e != nil {
		if e["url_source"] == "env" {
			out["tool_endpoint"] = object{"var": locator("app", slug, "tool_endpoint", "url")}
		} else {
			out["tool_endpoint"] = object{"url": e["url"]}
		}
	}
	return out
}

// remoteApp projects consumed App fields, dropping IDs and additions.
func remoteApp(s object, partial, redactLiteralEndpoint bool) object {
	bad := func() { fail("export", "invalid exported App", "remote") }
	present := func(m object, k string, required bool) bool {
		_, ok := m[k]
		if !ok && required {
			bad()
		}
		return ok
	}
	key := func(v any) string {
		k, ok := v.(string)
		if !ok || !nameRE.MatchString(k) {
			bad()
		}
		return k
	}
	ref := func(v any) any { return object{"slug": key(obj(v)["slug"])} }
	compaction := func(from, to object) {
		if v, ok := from["compaction"]; ok {
			policy := fields(obj(v), "model", "effort")
			if len(policy) == 0 {
				bad()
			}
			if model, ok := policy["model"]; ok {
				key(model)
			}
			if level, ok := policy["effort"]; ok && !slices.Contains(effortLevels, str(level)) {
				bad()
			}
			to["compaction"] = policy
		}
	}
	memory := func(v any) any {
		if !slices.Contains(memoryLevels, v) {
			bad()
		}
		return v
	}
	byWire := func(a []any) { sort.Slice(a, func(i, j int) bool { return wire(a[i]) < wire(a[j]) }) }
	set := func(v any, minimum, maximum int, read func(any) any) []any {
		a, ok := v.([]any)
		if !ok || len(a) < minimum || len(a) > maximum {
			bad()
		}
		out := []any{}
		for _, x := range a {
			r := read(x)
			if slices.ContainsFunc(out, func(y any) bool { return wire(y) == wire(r) }) {
				bad()
			}
			out = append(out, r)
		}
		byWire(out)
		return out
	}
	keys := func(v any) []any { return set(v, 1, 100, func(x any) any { return key(x) }) }
	dict := func(v any, read func(object) object) object {
		m := obj(v)
		if m == nil || len(m) > 100 {
			bad()
		}
		out := object{}
		for k, x := range m {
			key(k)
			if obj(x) == nil {
				bad()
			}
			out[k] = read(obj(x))
		}
		return out
	}
	displayName := func(m, out object, field string) {
		if v, ok := m[field]; ok {
			if caught(func() { display(object{field: v}, field, "export") }) != nil {
				bad()
			}
			out[field] = v
		}
	}
	out := object{}
	present(s, "name", !partial)
	displayName(s, out, "name")
	compaction(s, out)
	if v, ok := s["max_concurrent_runs"]; ok {
		if _, valid := exactInt(v, maxSafe, 1); !valid {
			bad()
		}
		out["max_concurrent_runs"] = v
	}
	for _, k := range []string{"default_model", "default_plan"} {
		if v, ok := s[k]; ok {
			out[k] = key(v)
		}
	}
	if present(s, "models", !partial) {
		out["models"] = dict(s["models"], func(b object) object {
			local := object{"model": ref(b["model"])}
			readRates(b, local, "pricing", "export", true)
			readEffort(b, local, false, "export", true)
			return local
		})
	}
	if present(s, "agents", !partial) {
		out["agents"] = dict(s["agents"], func(a object) object {
			local := object{"agent": ref(a["agent"])}
			compaction(a, local)
			if v, ok := a["max_steps"]; ok {
				if _, valid := exactInt(v, maxSafe, 1); !valid {
					bad()
				}
				local["max_steps"] = v
			}
			if v, ok := a["models"]; ok {
				local["models"] = keys(v)
			}
			if v, ok := a["default_model"]; ok {
				local["default_model"] = key(v)
			}
			if v, ok := a["storages"]; ok {
				local["storages"] = set(v, 0, 32, ref)
			}
			if v, ok := a["memory"]; ok {
				local["memory"] = memory(v)
			}
			return local
		})
	}
	if v, ok := s["quotas"]; ok {
		out["quotas"] = dict(v, func(q object) object {
			quota := fields(q, quotaFields...)
			validateQuota(quota, "export", "quotas")
			if agents, ok := q["agents"]; ok {
				quota["agents"] = keys(agents)
			}
			return quota
		})
	}
	if v, ok := s["plans"]; ok {
		out["plans"] = dict(v, func(p object) object {
			plan := object{}
			displayName(p, plan, "name")
			if v, ok := p["models"]; ok {
				plan["models"] = dict(v, func(rule object) object {
					out := object{}
					readEffort(rule, out, false, "export", true)
					return out
				})
			}
			if v, ok := p["agents"]; ok {
				plan["agents"] = dict(v, func(r object) object {
					rule := object{}
					if v, ok := r["input"]; ok {
						if _, ok := v.(bool); !ok {
							bad()
						}
						rule["input"] = v
					}
					if v, ok := r["models"]; ok {
						rule["models"] = object{"allowed": keys(obj(v)["allowed"])}
					}
					if v, ok := r["default_model"]; ok {
						rule["default_model"] = key(v)
					}
					if v, ok := r["tools"]; ok {
						rule["tools"] = object{"allowed": set(obj(v)["allowed"], 0, 100, ref)}
					}
					if v, ok := r["memory"]; ok {
						rule["memory"] = memory(v)
					}
					return rule
				})
			}
			if v, ok := p["limits"]; ok {
				plan["limits"] = planLimits(v, obj(out["quotas"]), "export", "limits", true)
			}
			return plan
		})
	}
	if v, ok := s["tool_endpoint"]; ok {
		// Neither address in an env-backed change is projected, even if present.
		switch e := obj(v); {
		case e != nil && (e["url_source"] == "env" || e["url_source"] == "value" && redactLiteralEndpoint):
			out["tool_endpoint"] = fields(e, "url_source")
		case e != nil && e["url_source"] == "value" && str(e["url"]) != "":
			out["tool_endpoint"] = fields(e, "url", "url_source")
		default:
			bad()
		}
	}
	return out
}

// readRemoteSpec validates consumed response fields and returns only safe fields.
// A nil result is invalid; an empty object is a valid partial spec.
func readRemoteSpec(kind string, s object, partial, redactLiteralEndpoint bool) object {
	if s == nil {
		return nil
	}
	if kind == "app" {
		var out object
		if caught(func() { out = remoteApp(s, partial, redactLiteralEndpoint) }) != nil {
			return nil
		}
		return out
	}
	if _, ok := s["name"]; !ok && !partial {
		return nil
	}
	for _, k := range []string{"name", "description", "instruction", "current_contract"} {
		if v, ok := s[k]; ok {
			if _, ok := v.(string); !ok {
				return nil
			}
		}
	}
	if v, ok := s["enabled"]; ok {
		if _, ok := v.(bool); !ok {
			return nil
		}
	}
	var out object
	readArray := func(field string, required bool, read func(object) object) bool {
		v, ok := s[field]
		if !ok {
			return !required
		}
		a, ok := v.([]any)
		if !ok {
			return false
		}
		safe := []any{}
		for _, v := range a {
			m := obj(v)
			if m == nil {
				return false
			}
			p := read(m)
			if p == nil {
				return false
			}
			safe = append(safe, p)
		}
		out[field] = safe
		return true
	}
	switch kind {
	case "model":
		out = fields(s, "name", "description")
		if caught(func() {
			readRates(s, out, "cost", "export", true)
			readEffort(s, out, true, "export", true)
		}) != nil {
			return nil
		}
		if v, ok := s["limits"]; ok {
			m := obj(v)
			if m == nil {
				return nil
			}
			contextN, cok := exactInt(m["context_window_tokens"], maxSafe, 1)
			outputN, ook := exactInt(m["max_output_tokens"], maxSafe, 1)
			if !cok || !ook || outputN > contextN {
				return nil
			}
			if n, ok := m["min_output_tokens"]; ok {
				if _, valid := exactInt(n, outputN, 1); !valid {
					return nil
				}
			}
			out["limits"] = fields(m, modelLimitFields...)
		}
		if v, ok := s["capabilities"]; ok {
			m := obj(v)
			if !validModalities(list(m["input_modalities"]), m["output_modalities"]) {
				return nil
			}
			out["capabilities"] = fields(m, modalityFields...)
		}
		if !readArray("connections", !partial, func(m object) object {
			if !nameRE.MatchString(str(m["slug"])) || !slices.Contains([]string{"api_key", "none"}, str(obj(m["credentials"])["mode"])) {
				return nil
			}
			if v, ok := m["enabled"]; ok {
				if _, ok := v.(bool); !ok {
					return nil
				}
			}
			if v, ok := m["route_weight"]; ok {
				if _, ok := exactInt(v, maxSafe, 1); !ok {
					return nil
				}
			}
			for _, k := range []string{"name", "provider", "model", "api", "base_url"} {
				if v, ok := m[k]; ok {
					if _, ok := v.(string); !ok {
						return nil
					}
				}
			}
			if invalidConnectionOption(m) != "" || s["effort"] != nil && m["thinking"] == "disabled" {
				return nil
			}
			p := fields(m, portableConnectionFields...)
			if caught(func() { readRates(m, p, "cost", "export", true) }) != nil {
				return nil
			}
			p["credentials"] = fields(obj(m["credentials"]), "mode")
			return p
		}) {
			return nil
		}
	case "tool":
		out = fields(s, "name", "description", "enabled", "current_contract")
		if !readArray("contracts", !partial, func(m object) object {
			if !contractRE.MatchString(str(m["name"])) || !slices.Contains([]string{"client", "server_webhook"}, str(m["type"])) || obj(m["input_schema"]) == nil || obj(m["output_schema"]) == nil {
				return nil
			}
			p := fields(m, "name", "description", "type", "input_schema", "output_schema")
			if w, ok := m["webhook"]; ok {
				m := obj(w)
				if _, ok := exactInt(m["timeout_seconds"], 30, 1); !ok {
					return nil
				}
				p["webhook"] = fields(m, "timeout_seconds", "invocation_name")
			}
			return p
		}) {
			return nil
		}
	case "agent":
		out = fields(s, "name", "description", "instruction")
		if !readArray("tools", !partial, func(m object) object {
			if !nameRE.MatchString(str(m["slug"])) {
				return nil
			}
			if v, ok := m["contract"]; ok && !contractRE.MatchString(str(v)) {
				return nil
			}
			return fields(m, "slug", "contract")
		}) {
			return nil
		}
	}
	return out
}
