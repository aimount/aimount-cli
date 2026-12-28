package cli

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// The Project publisher cannot see flat Tools, Storage or Access. In
// particular, it must never mistake an Environment Stack for a prune request.
func rejectEnvironmentStack(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	incompatible := commandError("environment_stack", "This Stack targets an Environment. Project commands cannot publish or replace it.", 1)
	for _, name := range []string{"aimount.yaml", "app.yaml", "access.yaml", "environments", "storages"} {
		if _, e := root.Lstat(name); !os.IsNotExist(e) {
			return incompatible
		}
	}
	for _, pattern := range []string{"tools/*.yaml", "models/*.yaml", "agents/*/agent.yaml"} {
		files, err := fs.Glob(root.FS(), pattern)
		if err != nil {
			return err
		}
		for _, file := range files {
			if strings.HasPrefix(file, "tools/") {
				return incompatible
			}
			data, _, e := boundedPullFile(root, file, 256<<10)
			if e != nil {
				continue
			}
			doc, _ := parseYAML(string(data), file)
			s := obj(doc["spec"])
			if doc["enabled"] != nil || s["type"] != nil || s["modes"] != nil {
				return incompatible
			}
		}
	}
	return nil
}

// Merge only existing documents. A complete new or replacement document may
// contain literal nulls (e.g. JSON Schema const) which are not deletions.
func mergeLayer(base, patch object) object {
	if base == nil {
		base = object{}
	}
	for k, v := range patch {
		switch {
		case v == nil:
			delete(base, k)
		case obj(v) != nil:
			base[k] = mergeLayer(obj(base[k]), obj(v))
		default:
			base[k] = v
		}
	}
	return base
}

func layerOrder(config object, dirs []string, selected string) []string {
	const file = "aimount.yaml"
	parents := map[string]string{}
	for _, name := range dirs {
		if nameRE.MatchString(name) {
			parents[name] = ""
		}
	}
	if v, ok := config["environments"]; ok {
		if obj(v) == nil {
			fail(file, "expected Environment definitions")
		}
		for name, raw := range obj(v) {
			technical(name, file, false)
			def := strictObject(raw, []string{"extends"}, nil, file)
			if p, ok := def["extends"]; ok {
				technical(p, file, false)
			}
			parents[name] = str(def["extends"])
		}
	}
	if selected != "" {
		technical(selected, file, false)
	}
	// Validate all declarations, but read resource files only on the chosen path.
	checked := map[string]bool{}
	for name := range parents {
		seen := map[string]bool{}
		for n := name; n != "" && !checked[n]; n = parents[n] {
			if _, ok := parents[n]; !ok {
				fail(file, "missing extends parent")
			}
			if seen[n] {
				fail(file, "cyclic Environment inheritance")
			}
			seen[n] = true
		}
		maps.Copy(checked, seen)
	}
	var layers []string
	for n := selected; n != ""; n = parents[n] {
		if !checked[n] {
			fail(file, "unknown local Environment")
		}
		layers = append(layers, "environments/"+n)
	}
	layers = append(layers, "")
	slices.Reverse(layers)
	return layers
}

func stackConfig(root *os.Root) (object, error) {
	const p = "aimount.yaml"
	data, _, err := boundedPullFile(root, p, 256<<10)
	if err != nil {
		return nil, commandError("invalid_config", "Cannot read aimount.yaml", 1)
	}
	if data == nil {
		return nil, nil
	}
	m, err := parseYAML(string(data), p)
	if err != nil {
		return nil, err
	}
	err = caught(func() {
		strictObject(m, strings.Fields("app environment environments dev generate"), nil, p)
		if v, ok := m["dev"]; ok {
			dev := strictObject(v, strings.Fields("forward_to events_to env_file"), nil, p)
			for _, key := range []string{"forward_to", "events_to"} {
				if addr, ok := dev[key]; ok && !localReceiver(str(addr)) {
					fail(p, "dev."+key+" requires HTTP or HTTPS on localhost, 127.0.0.1 or [::1] with an explicit port")
				}
			}
			if file, ok := dev["env_file"]; ok {
				if name := str(file); name == "" || path.IsAbs(name) || strings.ContainsAny(name, "\x00\r\n") {
					fail(p, "dev.env_file requires a relative path")
				}
			}
		}
		if v, ok := m["app"]; ok && !appAddress(str(v)) {
			fail(p, "invalid App address")
		}
		if v, ok := m["environment"]; ok && !validSelector(str(v), "env") {
			fail(p, "invalid Environment address")
		}
	})
	return m, err
}

func buildEnvironment(ctx context.Context, dir, selected string) (stack, config object, err error) {
	return readEnvironment(ctx, dir, selected, nil)
}

func readEnvironment(ctx context.Context, dir, selected string, source map[string]pullEntry) (stack, config object, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	config, err = stackConfig(root)
	if err != nil {
		return nil, nil, err
	}
	err = caught(func() {
		remaining := 32 << 20
		read := func(p string) []byte {
			data, mode, e := boundedPullFile(root, p, 256<<10)
			remaining -= len(data)
			if e != nil || remaining < 0 || !utf8.Valid(data) {
				fail(p, "unreadable or oversized Stack file", "discovery")
			}
			if source != nil && data != nil {
				source[p] = pullEntry{Path: p, Before: pullHash(data), Mode: uint32(mode)}
			}
			return data
		}
		parse := func(data []byte, p string) object {
			m, e := parseYAML(string(data), p)
			if e != nil {
				panic(e)
			}
			return m
		}
		children := func(p string) []string {
			info, e := root.Lstat(p)
			if os.IsNotExist(e) {
				return nil
			}
			if e != nil || !info.IsDir() {
				fail(p, "expected a directory, not a link or file", "discovery")
			}
			d, e := root.Open(p)
			if e != nil {
				fail(p, "cannot open directory", "discovery")
			}
			defer d.Close()
			names, e := d.Readdirnames(-1)
			if e != nil {
				fail(p, "cannot read directory", "discovery")
			}
			slices.Sort(names)
			return names
		}
		docs := map[string]object{}
		instructions := map[string]string{}
		dirs := children("environments")
		if source != nil && selected != "" {
			dirs = append(dirs, selected)
		}
		for _, layer := range layerOrder(config, dirs, selected) {
			if layer != "" {
				if st, e := root.Lstat(layer); !os.IsNotExist(e) && (e != nil || !st.IsDir()) {
					fail(layer, "unsafe Environment directory")
				}
			}
			reject := func(rel string) {
				p := path.Join(layer, rel)
				if _, e := root.Lstat(p); !os.IsNotExist(e) {
					fail(p, "retired Stack layout", "discovery")
				}
			}
			reject("project.yaml")
			reject("apps")
			apply := func(rel string) {
				p := path.Join(layer, rel)
				raw := read(p)
				if raw == nil {
					return
				}
				doc := parse(raw, p)
				action, explicit := doc["override"]
				if explicit {
					if layer == "" {
						fail(p, "override requires a layer")
					}
					delete(doc, "override")
				} else {
					action = "merge"
				}
				switch action {
				case "remove":
					if len(doc) != 0 {
						fail(p, "remove accepts no settings")
					}
					delete(docs, rel)
					delete(instructions, rel)
					return
				case "merge":
					if docs[rel] != nil {
						patch := doc
						doc = mergeLayer(docs[rel], patch)
						if rel == "app.yaml" {
							for _, key := range []string{"tool_endpoint", "event_endpoint", "transcription"} {
								if v, explicit := patch[key]; explicit && v == nil {
									doc[key] = nil
								}
							}
						}
					}
				case "replace":
				default:
					fail(p, "invalid override")
				}
				docs[rel] = doc
			}
			apply("app.yaml")
			apply("access.yaml")
			for _, group := range []string{"models", "tools", "storages", "agents"} {
				for _, name := range children(path.Join(layer, group)) {
					if ctx.Err() != nil {
						return
					}
					rel := group + "/" + name
					if group == "agents" || group == "tools" && !strings.HasSuffix(name, ".yaml") {
						st, e := root.Lstat(path.Join(layer, rel))
						if e != nil || st.Mode()&os.ModeSymlink != 0 {
							fail(rel, "unsafe resource path")
						}
						if !st.IsDir() {
							continue
						}
						if group == "tools" {
							reject(rel + "/contracts")
							reject(rel + "/tool.yaml")
							continue
						}
						reject(rel + "/policies")
						def := rel + "/agent.yaml"
						apply(def)
						if data := read(path.Join(layer, rel, "instruction.md")); data != nil {
							instructions[def] = string(data)
						}
					} else if strings.HasSuffix(name, ".yaml") {
						apply(rel)
					}
				}
			}
		}
		for file := range instructions {
			if docs[file] == nil {
				fail(file, "instruction without Agent")
			}
		}
		if len(docs) == 0 && source == nil {
			fail(dir, "no resource definitions", "discovery")
		}
		stack = object{"models": object{}, "agents": object{}, "tools": object{}, "storages": object{}}
		for _, file := range slices.Sorted(maps.Keys(docs)) {
			doc := docs[file]
			group, tail, resource := strings.Cut(file, "/")
			if !resource {
				stack[strings.TrimSuffix(file, ".yaml")] = doc
				continue
			}
			slug := strings.TrimSuffix(tail, ".yaml")
			if group == "agents" {
				slug = strings.TrimSuffix(tail, "/agent.yaml")
			}
			technical(slug, file, false)
			strictObject(doc, strings.Fields("version kind slug enabled spec"), strings.Fields("version kind slug spec"), file)
			if !numberIs(doc["version"], 1) || doc["kind"] != strings.TrimSuffix(group, "s") || slug != doc["slug"] || slug == "new" || obj(doc["spec"]) == nil {
				fail(file, "invalid resource identity or spec")
			}
			s := obj(doc["spec"])
			display(s, "name", file)
			if _, ok := s["enabled"]; ok {
				fail(file, "enabled belongs on the resource")
			}
			s["enabled"] = true
			if v, ok := doc["enabled"]; ok {
				boolean(v, file)
				s["enabled"] = v
			}
			if group == "agents" {
				if _, ok := s["instruction"]; ok {
					fail(file, "use instruction.md")
				}
				text(instructions[file], 128<<10, file, true)
				s["instruction"] = instructions[file]
			}
			obj(stack[group])[slug] = s
		}
		validateEnvironment(stack)
		if body := wire(stack); body == "null" || len(body) > 16<<20 {
			fail(dir, "invalid or oversized Stack")
		}
	})
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return
}
