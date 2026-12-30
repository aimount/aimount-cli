package cli

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

var decimalInput = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,6})?$`)

func amount(value any, path, field string) string {
	s := str(value)
	if n, ok := value.(json.Number); ok {
		s = n.String()
	}
	if len(s) > 32 || !decimalInput.MatchString(s) {
		fail(path, field+": expected a nonnegative decimal with at most six fractional digits")
	}
	return s
}

var effortLevels = strings.Fields("none minimal low medium high xhigh max")

func readEffort(from object, path string) {
	v, present := from["effort"]
	if !present {
		return
	}
	m := strictObject(v, []string{"allowed", "default"}, nil, path)
	allowed := list(m["allowed"])

	if len(allowed) == 0 || len(allowed) > len(effortLevels) {
		fail(path, "effort.allowed: expected a nonempty list of native levels")
	}
	for i, level := range allowed {
		if !slices.Contains(effortLevels, str(level)) || slices.Contains(allowed[:i], level) {
			fail(path, "effort.allowed: unknown or duplicate level")
		}
	}
	if level, ok := m["default"]; ok {
		if !slices.Contains(allowed, level) {
			fail(path, "effort.default: expected an allowed native level")
		}
	} else if len(allowed) != 1 {
		fail(path, "effort.default: required for multiple Model levels")
	}
}
