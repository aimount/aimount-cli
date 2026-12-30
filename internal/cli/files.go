package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math/big"
	"net/url"
	"regexp"
	"slices"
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
	compatibleChat := n["provider"] == "custom" && n["api"] == "chat_completions"
	if v, ok := n["thinking"]; ok && (!compatibleChat || v != "disabled") {
		return "thinking"
	}
	if v, ok := n["output_token_parameter"]; ok && (!compatibleChat || v != "max_tokens") {
		return "output_token_parameter"
	}
	return ""
}

// YAML values retain exact schema tokens and canonical domain field order.
func yamlNode(v any) *yaml.Node {
	switch x := v.(type) {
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
		order = strings.Fields("version kind slug enabled spec")
	case m["capabilities"] != nil:
		order = strings.Fields("name description type limits capabilities cost pricing effort connections")
	case m["provider"] != nil:
		order = portableConnectionFields
	case m["context_window_tokens"] != nil:
		order = modelLimitFields
	case m["input_modalities"] != nil:
		order = modalityFields
	case m["input_schema"] != nil:
		order = strings.Fields("name description visibility timeout_seconds input_schema output_schema metadata_schema")
	case m["modes"] != nil:
		order = strings.Fields("name description modes default_mode tools storages memory")
	case m["metric"] != nil:
		order = strings.Fields("name agents modes models model_types metric period limit enforcement visible")
	case m["output"] != nil:
		order = strings.Fields("input cached_input cache_write output reasoning tiers")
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
