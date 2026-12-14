package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Result struct {
	Command  string
	Value    any
	Warnings []string
	Next     string
}
type runner struct {
	ctx    context.Context
	in     io.Reader
	errOut io.Writer
	env    map[string]string
	input  *bufio.Reader
}

func (r *runner) ask(message string, o Options) (string, error) {
	if o.NonInteractive {
		return "", commandError("confirmation_required", message, 3)
	}
	fmt.Fprint(r.errOut, message+" ")
	if r.input == nil {
		r.input = bufio.NewReader(r.in)
	}
	type answer struct {
		s string
		e error
	}
	ready := make(chan answer, 1)
	go func() { s, e := r.input.ReadString('\n'); ready <- answer{s, e} }()
	var s string
	var e error
	select {
	case a := <-ready:
		s, e = a.s, a.e
	case <-r.ctx.Done():
		return "", commandError("cancelled", "Cancelled", 3)
	}
	if e != nil && e != io.EOF {
		return "", commandError("cancelled", "Cancelled", 3)
	}
	if r.ctx.Err() != nil {
		return "", commandError("cancelled", "Cancelled", 3)
	}
	return strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r"), nil
}
func (r *runner) confirm(message string, o Options, approved bool) error {
	if approved {
		return nil
	}
	s, e := r.ask(message+" [y/N]", o)
	if e != nil {
		return e
	}
	if strings.ToLower(s) != "y" {
		return commandError("cancelled", "Cancelled", 3)
	}
	return nil
}
func (r *runner) selectItem(items []any, message string, o Options, single bool) (object, error) {
	if len(items) == 0 {
		return nil, nil
	}
	for _, v := range items {
		m := obj(v)
		if m == nil || str(m["id"]) == "" {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
	}
	if single && len(items) == 1 {
		return obj(items[0]), nil
	}
	if o.NonInteractive {
		return nil, commandError("selection_required", message, 3)
	}
	for i, v := range items {
		m := obj(v)
		label := m["name"]
		fmt.Fprintf(r.errOut, "%d. %s (%s)\n", i+1, wire(label), wire(m["id"]))
	}
	s, e := r.ask(message+" (empty cancels):", o)
	if e != nil {
		return nil, e
	}
	if s == "" {
		return nil, commandError("cancelled", "Selection cancelled; authentication is retained", 3)
	}
	i, e := strconv.Atoi(s)
	if e != nil || i < 1 || i > len(items) {
		return nil, commandError("selection_invalid", "Invalid selection", 1)
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil, commandError("selection_invalid", "Invalid selection", 1)
		}
	}
	return obj(items[i-1]), nil
}

// Export uses only primary slugs. Validate its staged graph before local publication.
func validateExportGraph(desired graph) error {
	included := func(kind, slug string) object {
		for _, r := range desired.group(kind) {
			if r["slug"] == slug {
				return r
			}
		}
		return nil
	}
	for _, kind := range []string{"model", "tool", "agent", "app"} {
		seen := map[string]bool{}
		for _, r := range desired.group(kind) {
			slug := str(r["slug"])
			if seen[slug] {
				return commandError("duplicate_identity", "Several definitions resolve to one resource", 1)
			}
			seen[slug] = true
		}
	}
	for _, a := range desired.Apps {
		s := obj(a["spec"])
		usable := func(kind, slug string) (object, error) {
			r := included(kind, slug)
			label := strings.ToUpper(kind[:1]) + kind[1:] + " " + slug
			if r == nil {
				return nil, commandError("incomplete_graph", "App "+str(a["slug"])+": "+label+" missing locally", 1)
			}
			if a["archived"] != true && r["archived"] == true {
				return nil, commandError("invalid_lifecycle", "App "+str(a["slug"])+": active App requires active "+label, 1)
			}
			return r, nil
		}
		for _, k := range slices.Sorted(maps.Keys(obj(s["models"]))) {
			if _, e := usable("model", str(obj(obj(obj(s["models"])[k])["model"])["slug"])); e != nil {
				return e
			}
		}
		agents := map[string]object{}
		for _, k := range slices.Sorted(maps.Keys(obj(s["agents"]))) {
			agent, e := usable("agent", str(obj(obj(obj(s["agents"])[k])["agent"])["slug"]))
			if e != nil {
				return e
			}
			agents[k] = agent
		}
		for _, p := range slices.Sorted(maps.Keys(obj(s["plans"]))) {
			rules := obj(obj(obj(s["plans"])[p])["agents"])
			for _, k := range slices.Sorted(maps.Keys(rules)) {
				for _, t := range objects(obj(obj(rules[k])["tools"])["allowed"]) {
					if !slices.ContainsFunc(objects(obj(agents[k]["spec"])["tools"]), func(r object) bool { return r["slug"] == t["slug"] }) {
						return commandError("incomplete_graph", "App "+str(a["slug"])+": Plan "+p+" Tool "+str(t["slug"])+" is not a Tool of local Agent "+k, 1)
					}
				}
			}
		}
	}
	for _, a := range desired.Agents {
		s := obj(a["spec"])
		for _, r := range objects(s["tools"]) {
			t := included("tool", str(r["slug"]))
			if t == nil {
				return commandError("incomplete_graph", "Agent "+str(a["slug"])+": Tool/Contract missing locally", 1)
			}
			if r["contract"] != nil {
				found := false
				for _, c := range objects(obj(t["spec"])["contracts"]) {
					found = found || c["name"] == r["contract"]
				}
				if !found {
					return commandError("incomplete_graph", "Agent "+str(a["slug"])+": Tool/Contract missing locally", 1)
				}
			}
		}
	}
	return nil
}
func pullLocators(g graph, locs map[string]string, bindings []object) (map[string]string, error) {
	bad := func() (map[string]string, error) {
		return nil, commandError("stack_binding_conflict", "Uncertain or changed locator parent correspondence; retry explicitly", 2)
	}
	ids := make(map[[2]string]string, len(bindings))
	for _, b := range bindings {
		k := [2]string{str(b["kind"]), str(b["slug"])}
		if _, exists := ids[k]; exists {
			return bad()
		}
		ids[k] = str(b["id"])
	}
	out := map[string]string{}
	for key, v := range locs {
		parts := strings.Split(key, "/")
		if len(parts) != 4 {
			return bad()
		}
		kind, alias, target, purpose := parts[0], parts[1], parts[2], parts[3]
		id := ids[[2]string{kind, alias}]
		if id == "" {
			continue
		}
		parent := ""
		for _, r := range g.group(kind) {
			slug := str(r["slug"])
			if ids[[2]string{kind, slug}] != id {
				continue
			}
			if parent != "" {
				return bad()
			}
			parent = slug
		}
		if parent == "" {
			return bad()
		}
		k := kind + "/" + parent + "/" + target + "/" + purpose
		if prior, ok := out[k]; ok && prior != v {
			return bad()
		}
		out[k] = v
	}
	return out, nil
}

func (r *runner) run(o Options) (Result, error) {
	result := Result{Command: o.Command, Warnings: []string{}}
	finish := func(command string, v any) (Result, error) {
		result.Command = command
		result.Value = v
		return result, nil
	}
	bad := func(code, message string) (Result, error) { return result, commandError(code, message, 1) }
	if o.Command == "pull" || o.Command == "plan" || o.Command == "apply" {
		root, lock, err := openResourceRoot(o.Root)
		if err != nil {
			return result, err
		}
		defer lock.Close()
		o.Root = root
		if o.Recover {
			if err := recoverPull(root); err != nil {
				return result, err
			}
			return finish("pull", object{"recovered": true, "files": []string{}})
		}
		if err := noPendingPull(o.Root); err != nil {
			if o.NonInteractive {
				return result, err
			}
			if e := r.confirm("Interrupted pull in "+textValue(o.Root)+". Recover local files before continuing?", o, false); e != nil {
				return result, e
			}
			if e := recoverPull(root); e != nil {
				return result, e
			}
		}
	}
	if o.Command == "unlink" {
		root, err := openStackDirectory(o.Root)
		if err != nil {
			return result, err
		}
		if root == nil {
			return finish("unlink", object{"unlinked": false})
		}
		defer root.Close()
		removed, err := updateBinding(root, "", "")
		if err != nil {
			return result, err
		}
		return finish("unlink", object{"unlinked": removed})
	}
	directory, e := globalDirectory()
	if e != nil {
		return result, e
	}
	configPath, authPath := filepath.Join(directory, "config.json"), filepath.Join(directory, "auth.json")
	config := object{}
	if o.API == "" || o.Project != "" && nameRE.MatchString(o.Project) || slices.Contains([]string{"auth", "org", "project", "status", "link"}, o.Command) {
		config, e = readState(configPath, "config")
		if e != nil {
			return result, e
		}
	}
	api := o.API
	if api == "" {
		value := "https://api.aimount.io"
		if v, ok := config["api_url"]; ok {
			value = str(v)
		}
		api, e = normalizeAPI(value)
		if e != nil {
			return result, e
		}
	}
	_, explicitToken := r.env["AIMOUNT_ACCESS_TOKEN"]
	auth := object{"tokens": object{}}
	logout := o.Command == "auth" && o.Args[0] == "logout"
	if !explicitToken || logout {
		auth, e = readState(authPath, "auth")
		if e != nil {
			return result, e
		}
	}
	if logout {
		if e = updateAuth(authPath, api, "", true); e != nil {
			return result, e
		}
		if explicitToken {
			result.Warnings = append(result.Warnings, "AIMOUNT_ACCESS_TOKEN remains selected; logout removed saved authorization only")
		}
		return finish("auth logout", object{"api": api, "logged_out": true})
	}
	source := "saved PAT"
	savedToken := str(obj(auth["tokens"])[api])
	token := savedToken
	if explicitToken {
		source = "AIMOUNT_ACCESS_TOKEN"
		token = r.env["AIMOUNT_ACCESS_TOKEN"]
		if strings.TrimSpace(token) == "" {
			return bad("credential_invalid", "AIMOUNT_ACCESS_TOKEN is empty")
		}
	}
	client := newClient(api, token)
	defer client.http.CloseIdleConnections()
	var identity object
	login := o.Command == "auth" && o.Args[0] == "login"
	if token != "" {
		identity, e = client.request(r.ctx, "GET", "/v0/auth/identity", "", "")
		if e != nil {
			a, ok := e.(*APIError)
			if !(login && !explicitToken && ok && a.Status == http.StatusUnauthorized && a.Code == "invalid_credential") {
				return result, e
			}
			token = ""
		}
	}
	// Environment tokens and non-interactive login only verify existing authority.
	needsConsent := !explicitToken && !o.NonInteractive && !hasCLIGrants(identity)
	if login && (token == "" || needsConsent) {
		if o.NonInteractive {
			return bad("interactive_login_required", "Run 'aimount auth login' in an interactive terminal or supply AIMOUNT_ACCESS_TOKEN")
		}
		previousUser := str(obj(identity["principal"])["user_id"])
		token, e = deviceLogin(r.ctx, api, r.errOut)
		if e != nil {
			return result, e
		}
		if r.ctx.Err() != nil {
			return result, commandError("cancelled", "Device login cancelled; no local publication", 3)
		}
		client = newClient(api, token)
		defer client.http.CloseIdleConnections()
		identity, e = client.request(r.ctx, "GET", "/v0/auth/identity", "", "")
		if e != nil {
			return result, e
		}
		if r.ctx.Err() != nil {
			return result, commandError("cancelled", "Device login cancelled; no local publication", 3)
		}
		if !hasCLIGrants(identity) {
			return bad("device_consent_required", "Device login did not grant all requested permissions; saved authorization was not replaced")
		}
		if previousUser != "" && previousUser != obj(identity["principal"])["user_id"] {
			return bad("account_changed", "Device consent came from a different account; saved authorization was not replaced")
		}
		if e = updateAuthContext(r.ctx, authPath, api, token, false, &savedToken); e != nil {
			return result, e
		}
		prior := obj(obj(config["contexts"])[api])
		orgs, e := client.pages(r.ctx, "/v0/organizations")
		if e != nil {
			return result, e
		}
		var chosen object
		if prior["user_id"] == obj(identity["principal"])["user_id"] {
			for _, v := range orgs {
				if obj(v)["id"] == prior["organization_id"] {
					chosen = obj(v)
					break
				}
			}
		}
		if chosen == nil {
			chosen, e = r.selectItem(orgs, "Choose Organization", o, true)
			if e != nil {
				return result, e
			}
		}
		contexts := obj(config["contexts"])
		if contexts == nil {
			contexts = object{}
			config["contexts"] = contexts
		}
		context := object{"user_id": obj(identity["principal"])["user_id"]}
		if chosen != nil {
			context["organization_id"] = chosen["id"]
		}
		contexts[api] = context
		if e = atomicJSON(configPath, config); e != nil {
			return result, e
		}
		if chosen == nil {
			result.Warnings = append(result.Warnings, "Ask for an Organization invitation in Aimount Cloud, then run aimount org switch")
		}
		return finish("auth login", object{"api": api, "identity": identity, "authenticated": true, "organization": chosen})
	}
	if token == "" || str(obj(identity["principal"])["user_id"]) == "" {
		return bad("authentication_required", "Run auth login or supply AIMOUNT_ACCESS_TOKEN")
	}
	if o.Command == "auth" {
		return finish("auth "+o.Args[0], object{"api": api, "identity": identity, "credential_source": source})
	}
	organization := ""
	context := obj(obj(config["contexts"])[api])
	if context["user_id"] == obj(identity["principal"])["user_id"] {
		organization = str(context["organization_id"])
	}
	if o.Command == "org" && o.Args[0] == "list" {
		items, err := client.pages(r.ctx, "/v0/organizations")
		if err != nil {
			return result, err
		}
		return finish("org list", object{"api": api, "organization_id": nullable(organization), "items": items})
	}
	if o.Organization != "" {
		organization, e = client.orgID(r.ctx, o.Organization)
		if e != nil {
			return result, e
		}
	}
	if o.Command == "org" && o.Args[0] == "switch" {
		var chosen object
		if o.Organization != "" {
			chosen, e = client.request(r.ctx, "GET", "/v0/organizations/"+organization, "", "")
		} else {
			var items []any
			items, e = client.pages(r.ctx, "/v0/organizations")
			if e == nil {
				chosen, e = r.selectItem(items, "Choose Organization", o, false)
			}
		}
		if e != nil {
			return result, e
		}
		if chosen == nil {
			return bad("organization_required", "Obtain Organization access in Aimount Cloud, then run aimount org switch")
		}
		if !idValid(str(chosen["id"]), "org") {
			return result, &APIError{Status: 200, Code: "invalid_response"}
		}
		contexts := obj(config["contexts"])
		if contexts == nil {
			contexts = object{}
			config["contexts"] = contexts
		}
		contexts[api] = object{"user_id": obj(identity["principal"])["user_id"], "organization_id": chosen["id"]}
		config["api_url"] = api
		if e = atomicJSON(configPath, config); e != nil {
			return result, e
		}
		return finish("org switch", object{"api": api, "organization": chosen})
	}
	if o.Command == "project" && o.Args[0] == "create" {
		project, err := r.createProject(client, identity, organization, o)
		if err != nil {
			return result, err
		}
		return finish("project create", object{"api": api, "organization_id": organization, "project": project})
	}
	var bindingRoot *os.File
	binding := object{}
	if !(o.Project != "" && !slices.Contains([]string{"status", "link", "project"}, o.Command)) {
		bindingRoot, e = openStackDirectory(o.Root)
		if e != nil {
			return result, e
		}
		if bindingRoot != nil {
			defer bindingRoot.Close()
		}
		binding, e = currentBinding(bindingRoot)
		if e != nil {
			return result, e
		}
	}
	if o.Command == "project" {
		if organization == "" {
			return bad("organization_required", "Run aimount org switch, then aimount project list")
		}
		items, e := client.pages(r.ctx, "/v0/organizations/"+organization+"/projects")
		if e != nil {
			return result, e
		}
		return finish("project list", object{"api": api, "organization_id": organization, "items": items, "saved_project": binding["project_id"]})
	}
	projectID := o.Project
	if projectID != "" {
		projectID, e = client.projectID(r.ctx, projectID, organization)
		if e != nil {
			return result, e
		}
	}
	if projectID == "" {
		projectID = str(binding["project_id"])
	}
	if o.Command == "link" && o.Project == "" {
		if organization == "" {
			return bad("organization_required", "Run aimount org switch or aimount link org/project")
		}
		items, e := client.pages(r.ctx, "/v0/organizations/"+organization+"/projects")
		if e != nil {
			return result, e
		}
		items = append(items, object{"id": "new", "name": "Create Project"})
		chosen, e := r.selectItem(items, "Choose active Project in "+organization, o, false)
		if e != nil {
			return result, e
		}
		if chosen["id"] == "new" {
			chosen, e = r.createProject(client, identity, organization, o)
			if e != nil {
				return result, e
			}
			fmt.Fprintf(r.errOut, "Created Project %s. If linking does not complete, run 'aimount link id:%s'.\n", chosen["id"], chosen["id"])
		}
		projectID = str(chosen["id"])
	}
	if projectID == "" {
		if o.Command == "status" {
			return finish("status", object{"api": api, "identity": identity, "credential_source": source, "dir": o.Root, "organization_id": nullable(organization), "saved_project": binding["project_id"], "project": nil})
		}
		return bad("project_required", "Use --project, AIMOUNT_PROJECT or link")
	}
	if !idValid(projectID, "prj") {
		return result, &APIError{Status: 200, Code: "invalid_response"}
	}
	project, e := client.request(r.ctx, "GET", "/v0/projects/"+projectID, "", "")
	if e != nil {
		return result, e
	}
	if project["status"] != "active" {
		return bad("project_unavailable", "Target Project is inactive")
	}
	projectSource := "local binding"
	if o.Project != "" {
		projectSource = "--project/AIMOUNT_PROJECT"
	} else if o.Command == "link" {
		projectSource = "interactive"
	}
	target := object{"api": api, "project": project, "prune": o.Prune, "project_source": projectSource, "credential_source": source}
	path := "/v0/projects/" + projectID + "/stack"
	if o.Command == "status" {
		v := maps.Clone(target)
		v["identity"] = identity
		v["dir"] = o.Root
		v["organization_id"] = nullable(organization)
		v["saved_project"] = binding["project_id"]
		return finish("status", v)
	}
	if o.Command == "model" {
		if obj(identity["authentication"])["model_credentials"] != true {
			return bad("model_credentials_required", "Use an access token granted Model credential management or run 'aimount auth login' to approve it")
		}
		v, err := r.model(client, o, projectID)
		if err != nil {
			return result, err
		}
		return finish("model "+o.Args[0], v)
	}
	if o.Command == "app" || o.Command == apiKeys || o.Command == webhookSecrets || o.Command == connect {
		slug := o.App
		if o.Command == "app" {
			slug = o.Args[1]
		} else if !hasAppCredentials(identity) {
			if explicitToken {
				return bad("app_credentials_required", "AIMOUNT_ACCESS_TOKEN cannot manage App credentials; unset it before running 'aimount auth login' in a terminal")
			}
			return bad("app_credentials_required", "Run 'aimount auth login' in a terminal to approve App credential management")
		}
		bindings, e := client.discoveryBindings(r.ctx, path+"/bindings")
		if e != nil {
			return result, e
		}
		var app string
		for _, binding := range bindings {
			if binding["kind"] == "app" && (binding["slug"] == slug || "id:"+str(binding["id"]) == slug) {
				app = str(binding["id"])
				break
			}
		}
		if app == "" {
			return bad("app_not_found", "No App has that slug or alias in the target Project")
		}
		if o.Command == "app" {
			return finish("app info", object{"app_id": app, "selector": slug, "project": project, "api": api})
		}
		v, e := r.manageAppCredentials(client, o, projectID, app)
		if e != nil {
			return result, e
		}
		if o.Command == connect {
			return finish(connect, v)
		}
		return finish(o.Command+" "+o.Args[0], v)
	}
	if o.Command == "link" {
		if binding["project_id"] != projectID {
			if binding["project_id"] != nil {
				if e = r.confirm("Replace Project "+wire(binding["project_id"])+" with "+wire(projectID)+"?", o, o.Yes); e != nil {
					return result, e
				}
			}
			if bindingRoot == nil {
				if e = os.MkdirAll(o.Root, 0700); e != nil {
					return bad("binding_unavailable", "Cannot create Stack directory")
				}
				bindingRoot, e = openStackDirectory(o.Root)
				if e != nil || bindingRoot == nil {
					return bad("binding_unavailable", "Cannot open Stack directory")
				}
				defer bindingRoot.Close()
			}
			if _, e = updateBinding(bindingRoot, str(binding["project_id"]), projectID); e != nil {
				return result, e
			}
			if ignoreBinding(bindingRoot) != nil {
				result.Warnings = append(result.Warnings, ".gitignore could not be updated; binding was saved")
			}
		}
		return finish("link", target)
	}
	if o.Command == "pull" {
		var baseline object
		files, e := replaceRoot(r.ctx, o.Root, func(local pullSnapshot) (map[string]string, error) {

			if local.legacyPath != "" {
				return nil, &FileError{Diagnostic{"legacy_fields", "schema", local.legacyPath, "Legacy Stack YAML; manually rename root name to slug and spec.display_name to spec.name where present, keep var unchanged, then retry pull"}}
			}
			if len(local.locators) > 0 {
				var err error
				baseline, err = client.request(r.ctx, "GET", path+"/bindings", "", "")
				if err != nil {
					return nil, err
				}
			}
			g, e := client.stack(r.ctx, projectID)
			if e != nil {
				return nil, e
			}
			locs := local.locators
			if baseline != nil {
				locs, e = pullLocators(g, local.locators, objects(baseline["bindings"]))
				if e != nil {
					return nil, e
				}
			}
			files, err := render(g, locs)
			if err != nil {
				return nil, err
			}
			if err := r.reviewPull(o, api, project, local.files, files); err != nil {
				return nil, err
			}
			return files, nil
		}, func(stage string) error {
			staged, e := load(stage, nil, true)
			if e != nil {
				return e
			}
			if e := validateExportGraph(staged); e != nil {
				return e
			}
			if baseline != nil {
				fresh, e := client.request(r.ctx, "GET", path+"/bindings", "", "")
				if e != nil {
					return e
				}
				if wire(fresh["bindings"]) != wire(baseline["bindings"]) {
					return commandError("stack_binding_conflict", "Changed locator parent correspondence; retry explicitly", 2)
				}
			}
			return nil
		})
		if e != nil {
			return result, e
		}
		names := append([]string{}, slices.Sorted(maps.Keys(files))...)
		v := maps.Clone(target)
		v["files"] = names
		return finish("pull", v)
	}
	loaded, e := load(o.Root, r.env, false)
	if e != nil {
		return result, e
	}
	plan, e := r.planStack(o, client, path, loaded, project)
	if e != nil {
		return result, e
	}
	needed, e := requiredInputs(loaded, plan, r.env)
	if e != nil {
		return result, e
	}
	if o.Command == "plan" {
		return finish("plan", object{"target": target, "plan": plan})
	}
	if o.Command != "apply" {
		return bad("command_invalid", "Unsupported command")
	}
	if !o.Prune {
		var deletions []string
		for _, change := range objects(plan["changes"]) {
			if change["operation"] == "DELETE" {
				deletions = append(deletions, str(change["kind"])+"/"+str(change["slug"]))
			}
		}
		if len(deletions) > 0 {
			return result, commandError("stack_prune_required", "Would delete "+strings.Join(deletions, ", ")+". Review aimount plan and use aimount apply --prune to allow deletion.", 1)
		}
	}
	if o.RequireEmpty {
		readSet := obj(plan["read_set"])
		// Credential conditions can represent new keys, not existing Stack state.
		if len(list(readSet["resources"])) != 0 || len(list(readSet["bindings"])) != 0 {
			return result, commandError("stack_not_empty", "Project already has Stack resources or bindings; apply was not sent", 2)
		}
		if len(list(plan["changes"])) == 0 {
			return bad("stack_plan_empty", "The empty Project plan contains no changes; apply was not sent")
		}
	}
	if o.Output == "text" {
		fmt.Fprintf(r.errOut, "API: %s\nProject: %s (%s)\nWhole Project; prune=%t. Partial nonempty roots can remove remote resources.\n%s", textValue(api), textValue(str(project["id"])), textValue(str(project["name"])), o.Prune, semantic(plan))
	}
	if e = checkRequired(needed, r.env, o.NonInteractive); e != nil {
		return result, e
	}
	if len(list(plan["changes"])) > 0 {
		if e = r.confirm("Apply this complete Project plan?", o, o.Yes); e != nil {
			return result, e
		}
	}
	if e = r.fillSecrets(needed, o, client.token); e != nil {
		return result, e
	}
	serverTime, e := client.serverTime()
	if e != nil {
		return result, e
	}
	key := "s1." + strconv.FormatInt(serverTime, 10) + "." + uuid()
	body := wire(object{"graph": loaded, "prune": o.Prune, "read_set": plan["read_set"]})
	if len(body) > 16<<20 {
		return bad("payload_too_large", "Stack with supplied credentials exceeds 16 MiB")
	}
	for {
		ack, e := client.request(r.ctx, "POST", path+"/apply", body, key)
		if e == nil {
			v := maps.Clone(target)
			out := object{"target": v}
			for k, v := range ack {
				out[k] = v
			}
			if ack["changed"] == true && len(loaded.Apps) == 1 && loaded.Apps[0]["archived"] != true {
				for _, change := range objects(plan["changes"]) {
					if change["kind"] == "app" && change["operation"] == "CREATE" && change["slug"] == loaded.Apps[0]["slug"] {
						result.Next = "aimount app connect " + str(change["slug"])
					}
				}
			}
			return finish("apply", out)
		}
		a, ok := e.(*APIError)
		if !ok || !a.Unknown || o.NonInteractive {
			return result, e
		}
		if err := r.confirmRetry(o, a); err != nil {
			return result, err
		}
	}
}

func (r *runner) confirmRetry(o Options, a *APIError) error {
	fmt.Fprintln(r.errOut, "Outcome unknown. Leaving loses memory-only exact retry material; it does not cancel or roll back server effects.")
	if a.RetryAfter > 0 {
		d := time.Duration(a.RetryAfter * float64(time.Second))
		if d < 0 {
			d = time.Duration(1<<63 - 1)
		}
		if e := waitContext(r.ctx, d); e != nil {
			return commandError("cancelled", "Cancelled; outcome remains unknown", 3)
		}
	}
	return r.confirm("Retry the identical request/key/preconditions?", o, false)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
