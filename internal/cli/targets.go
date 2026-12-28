package cli

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

func validSelector(s, prefix string) bool {
	if id, ok := strings.CutPrefix(s, "id:"); ok {
		return idValid(id, prefix)
	}
	return nameRE.MatchString(s)
}
func validProjectSelector(s string) bool {
	if org, project, pair := strings.Cut(s, "/"); pair {
		return nameRE.MatchString(org) && nameRE.MatchString(project)
	}
	id, ok := strings.CutPrefix(s, "id:")
	return ok && idValid(id, "prj")
}

func appAddress(s string) bool {
	if org, slug, pair := strings.Cut(s, "/"); pair {
		return nameRE.MatchString(org) && nameRE.MatchString(slug)
	}
	id, ok := strings.CutPrefix(s, "id:")
	return ok && idValid(id, "app")
}

func checkAppSelectors(o Options, binding, team object) error {
	conflict := commandError("binding_conflict", "Conflicting App or Environment targets", 1)
	if binding["project_id"] != nil || o.Project != "" {
		return conflict
	}
	if !o.AppFlag && binding["app_id"] != nil && strings.HasPrefix(o.App, "id:") && o.App != "id:"+str(binding["app_id"]) {
		return conflict
	}
	for _, pair := range [][2]string{{o.App, str(team["app"])}, {o.Layer, str(team["environment"])}} {
		explicit, configured := pair[0], pair[1]
		if explicit != "" && configured != "" && explicit != configured && !(o.AppPicker && nameRE.MatchString(explicit)) && strings.HasPrefix(explicit, "id:") == strings.HasPrefix(configured, "id:") {
			return conflict
		}
	}
	return nil
}

const managementBase = "/v1/management/"

func (o Options) appInfo() bool { return o.Command == "app" && len(o.Args) > 0 && o.Args[0] == "info" }

func (c *Client) resolveAddress(ctx context.Context, path, prefix, slug string) (string, error) {
	item, err := c.request(ctx, "GET", managementBase+path+"/resolve?slug="+slug, "", "")
	if err != nil {
		return "", err
	}
	id := str(item["id"])
	if !idValid(id, prefix) || !nameRE.MatchString(str(item["slug"])) || item["alias"] != (slug != item["slug"]) {
		return "", &APIError{Status: 200, Code: "invalid_response"}
	}
	return id, nil
}

func (c *Client) listApps(ctx context.Context, selector string) ([]any, error) {
	path := managementBase + "organizations"
	var owners []any
	if selector != "" {
		id, ok := strings.CutPrefix(selector, "id:")
		if !ok {
			var err error
			id, err = c.resolveAddress(ctx, "organizations", "org", selector)
			if err != nil {
				return nil, err
			}
		}
		org, err := c.request(ctx, "GET", path+"/"+id, "", "")
		if err != nil {
			return nil, err
		}
		if org["id"] != id {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		owners = []any{org}
	} else {
		var err error
		owners, err = c.pages(ctx, path)
		if err != nil {
			return nil, err
		}
	}
	items := []any{}
	seen := map[string]bool{}
	for _, v := range owners {
		org := obj(v)
		if validateDiscoveryResource(org, "org") != nil {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
		apps, err := c.pages(ctx, path+"/"+str(org["id"])+"/apps")
		if err != nil {
			return nil, err
		}
		for _, v := range apps {
			app := obj(v)
			id := str(app["id"])
			if validateDiscoveryResource(app, "app") != nil || app["organization_id"] != org["id"] || app["status"] != "active" || app["type"] != "assistant" || seen[id] || len(items) >= 100000 {
				return nil, &APIError{Status: 200, Code: "invalid_response"}
			}
			seen[id] = true
			item := fields(app, "id", "slug", "name", "organization_id", "type", "status")
			item["organization"] = fields(org, "id", "slug", "name")
			items = append(items, item)
		}
	}
	return items, nil
}

func (c *Client) appTarget(ctx context.Context, o Options, binding, team object) (object, error) {
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	appID := str(binding["app_id"])
	var orgID string
	address := o.App
	if strings.Contains(str(team["app"]), "/") {
		address = str(team["app"])
	}
	if owner, slug, pair := strings.Cut(address, "/"); pair {
		var err error
		orgID, err = c.resolveAddress(ctx, "organizations", "org", owner)
		if err != nil {
			return nil, err
		}
		appID, err = c.resolveAddress(ctx, "organizations/"+orgID+"/apps", "app", slug)
		if err != nil {
			return nil, err
		}
	} else if o.App != "" {
		appID = strings.TrimPrefix(o.App, "id:")
	}
	if !idValid(appID, "app") {
		return nil, commandError("app_required", "Select an App with aimount link org/app", 1)
	}
	for _, v := range []string{o.App, str(team["app"])} {
		if id, ok := strings.CutPrefix(v, "id:"); ok && id != appID {
			return nil, commandError("binding_conflict", "App address and ID do not match", 1)
		}
	}
	if !o.AppFlag && binding["app_id"] != nil && binding["app_id"] != appID {
		return nil, commandError("binding_conflict", "App differs from the directory binding", 1)
	}
	path := managementBase + "apps/" + appID
	a, err := c.request(ctx, "GET", path, "", "")
	if err != nil {
		return nil, err
	}
	if validateDiscoveryResource(a, "app") != nil || a["id"] != appID || a["type"] != "assistant" || !idValid(str(a["organization_id"]), "org") || orgID != "" && a["organization_id"] != orgID {
		return nil, invalid
	}
	if a["status"] != "active" {
		return nil, commandError("app_unavailable", "Target App is inactive", 1)
	}
	orgID = str(a["organization_id"])
	org, err := c.request(ctx, "GET", managementBase+"organizations/"+orgID, "", "")
	if err != nil {
		return nil, err
	}
	if validateDiscoveryResource(org, "org") != nil || org["id"] != orgID {
		return nil, invalid
	}
	result := object{"app": fields(a, "id", "slug", "name", "organization_id", "type", "status"), "organization": fields(org, "id", "slug", "name")}
	if o.Command == "dev" {
		// App inventory exposes only the caller's own Personal. Never resolve a default.
		envs, ok := a["environments"].([]any)
		enabled, known := a["personal_enabled"].(bool)
		if !ok || !known {
			return nil, invalid
		}
		result["personal_enabled"] = enabled
		var sources []any
		for _, v := range envs {
			e := obj(v)
			if e["app_id"] != appID || !idValid(str(e["id"]), "env") || !nameRE.MatchString(str(e["slug"])) || str(e["type"]) == "" {
				return nil, invalid
			}
			if e["type"] != "personal" {
				if e["type"] == "production" || e["type"] == "development" {
					sources = append(sources, object{"id": e["id"], "name": e["slug"]})
				}
				continue
			}
			if result["environment"] != nil {
				return nil, invalid
			}
			result["environment"] = fields(e, "id", "app_id", "slug", "type")
		}
		result["sources"] = sources
		if selector := str(team["environment"]); selector != "" {
			e := obj(result["environment"])
			if selector != e["slug"] && selector != "id:"+str(e["id"]) {
				return nil, commandError("binding_conflict", "Configured Environment must match your existing Personal", 1)
			}
		}
		return result, nil
	}
	if o.Command == "link" || o.Command == "app" {
		result["app_id"] = appID
		return result, nil
	}
	resolved, err := c.resolveEnvironment(ctx, appID, o.Layer, str(team["environment"]))
	if err != nil {
		return nil, err
	}
	result["environment"] = resolved
	return result, nil
}

func (c *Client) resolveEnvironment(ctx context.Context, appID string, addresses ...string) (object, error) {
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	path := managementBase + "apps/" + appID + "/environments/resolve"
	selectors := url.Values{}
	for _, v := range addresses {
		if id, ok := strings.CutPrefix(v, "id:"); ok {
			selectors.Set("id", id)
		} else if v != "" {
			selectors.Set("slug", v)
		}
	}
	if len(selectors) > 0 {
		path += "?" + selectors.Encode()
	}
	env, err := c.request(ctx, "GET", path, "", "")
	if err != nil {
		return nil, err
	}
	for k := range selectors {
		if selectors.Get(k) != env[k] {
			return nil, invalid
		}
	}
	if env["app_id"] != appID || !idValid(str(env["id"]), "env") || !nameRE.MatchString(str(env["slug"])) || !slices.Contains([]string{"production", "development", "personal"}, str(env["type"])) {
		return nil, invalid
	}
	return fields(env, "id", "slug", "app_id", "type"), nil
}

func usesBinding(o Options) bool {
	if o.Command == "app" && len(o.Args) > 0 && (o.Args[0] == "list" || o.Args[0] == "create") {
		return false
	}
	return o.Command != "auth" && o.Command != "org" && o.Command != "project"
}

// A binding is local input, not permission to forward shell credentials.
func (o Options) targetAPI(binding object, env map[string]string) (string, error) {
	api := o.API
	if binding["app_id"] != nil && usesBinding(o) && !(o.APIFlag && o.AppFlag) {
		if api != "" && api != binding["api_url"] {
			return "", commandError("api_conflict", "API differs from the linked App. Specify both --api-url and --app for one call, or relink explicitly.", 1)
		}
		api = str(binding["api_url"])
	}
	if usesBinding(o) && binding["project_id"] != nil {
		bound := str(binding["api_url"])
		switch {
		case bound == "":
			if o.Command != "link" || api == "" {
				return "", commandError("binding_api_required", "Binding has no API. Run "+o.relinkHint()+" to confirm the installation.", 1)
			}
		case api == "":
			api = bound
		case api != bound && !(o.APIFlag && (o.ProjectFlag || o.Command == "link")):
			return "", commandError("api_conflict", "API differs from the directory binding. Specify both --api-url and --project for one call, or relink explicitly: "+o.relinkHint(), 1)
		}
	}
	if api == "" {
		api = defaultAPI
	}
	if _, present := env["AIMOUNT_ACCESS_TOKEN"]; present && api != defaultAPI && o.API == "" {
		return "", explicitAPIRequired()
	}
	return api, nil
}

func explicitAPIRequired() error {
	return commandError("explicit_api_required", "Before sending credentials to a custom API, set --api-url or AIMOUNT_API_URL explicitly.", 1)
}

// A name may be reused between list pages. Resolve the whole address in a single read.
func (c *Client) resolveNames(ctx context.Context, o Options, org, project string) (projectTarget, error) {
	path := "/v0/resolve?organization=" + org
	if project != "" {
		path += "&project=" + project
	}
	names, err := c.request(ctx, "GET", path, "", "")
	if a, ok := err.(*APIError); ok && a.Status == 404 {
		if project == "" {
			return projectTarget{}, commandError("organization_not_found", "Organization not found. Run: "+o.suggest("org list", ""), 1)
		}
		return projectTarget{}, commandError("project_not_found", "Project not found or unavailable. Run: "+o.suggest("project list --org "+org, ""), 1)
	}
	if err != nil {
		return projectTarget{}, err
	}
	valid := func(name object, prefix, requested string) bool {
		slug := str(name["slug"])
		return idValid(str(name["id"]), prefix) && nameRE.MatchString(slug) && name["alias"] == (slug != requested)
	}
	owner, item := obj(names["organization"]), obj(names["project"])
	if !valid(owner, "org", org) || project != "" && !valid(item, "prj", project) {
		return projectTarget{}, &APIError{Status: 200, Code: "invalid_response"}
	}
	return projectTarget{organization: str(owner["id"]), id: str(item["id"])}, nil
}

func (c *Client) organizationID(ctx context.Context, o Options, selector string) (string, error) {
	if id, ok := strings.CutPrefix(selector, "id:"); ok && idValid(id, "org") {
		return id, nil
	}
	resolved, err := c.resolveNames(ctx, o, selector, "")
	return resolved.organization, err
}

func (c *Client) projects(ctx context.Context, o Options, org string) ([]any, error) {
	path := "/v0/projects"
	if org != "" {
		path = "/v0/organizations/" + org + "/projects"
	}
	items, err := c.pages(ctx, path)
	if a, ok := err.(*APIError); ok && (a.Status == 403 || a.Status == 404) {
		return nil, fmt.Errorf("%w. Check access with %s", a, o.suggest("org list", ""))
	}
	return items, err
}

type projectTarget struct {
	id, organization string
	created          bool
}

func (r *runner) resolveProject(c *Client, o Options, identity object, saved string) (projectTarget, error) {
	if id, ok := strings.CutPrefix(o.Project, "id:"); ok {
		return projectTarget{id: id}, nil
	}
	if org, slug, pair := strings.Cut(o.Project, "/"); pair {
		return c.resolveNames(r.ctx, o, org, slug)
	}
	if o.Command != "link" || o.NonInteractive {
		return projectTarget{}, commandError("selection_required", "Specify org/project or id:prj_… to link a Project", 3)
	}
	items, err := c.projects(r.ctx, o, "")
	if err != nil {
		return projectTarget{}, err
	}
	var eligible []any
	if o.Project != "" {
		items = slices.DeleteFunc(items, func(item any) bool { return obj(item)["slug"] != o.Project })
		if len(items) == 0 {
			return projectTarget{}, commandError("project_not_found", "Project not found or unavailable. Run: "+o.suggest("project list", ""), 1)
		}
	} else if len(items) != 1 && obj(identity["authentication"])["project_create"] == true {
		eligible, err = c.creationOwners(r.ctx)
		if err != nil {
			return projectTarget{}, err
		}
	}
	chosen, err := r.pickProject(items, len(eligible) > 0, saved, o)
	if err != nil {
		return projectTarget{}, err
	}
	created := chosen == nil
	if created {
		chosen, err = r.createProject(c, identity, eligible, o)
		if err != nil {
			return projectTarget{}, err
		}
	}
	return projectTarget{id: str(chosen["id"]), organization: str(chosen["organization_id"]), created: created}, nil
}

func canCreateProject(owner object) bool {
	return owner["role"] == "owner" || owner["role"] == "administrator"
}
func (c *Client) creationOwners(ctx context.Context) ([]any, error) {
	items, err := c.pages(ctx, "/v0/organizations")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(v any) bool { return !canCreateProject(obj(v)) }), nil
}

func (r *runner) createApp(c *Client, identity object, o Options) (object, error) {
	if obj(identity["authentication"])["app_create"] != true {
		return nil, commandError("app_create_required", "Use a PAT with app_create or run aimount auth login --app-create", 1)
	}
	name, slug := o.ProjectName, o.ProjectSlug
	if o.NonInteractive && (name == "" || o.Organization == "") {
		return nil, commandError("app_input_required", "Provide --name and --org to create an App", 1)
	}
	var owner object
	var err error
	if o.Organization != "" {
		id, ok := strings.CutPrefix(o.Organization, "id:")
		if !ok {
			id, err = c.resolveAddress(r.ctx, "organizations", "org", o.Organization)
			if err != nil {
				return nil, err
			}
		}
		owner, err = c.request(r.ctx, "GET", managementBase+"organizations/"+id, "", "")
		if err != nil {
			return nil, err
		}
		if owner["id"] != id {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
	} else {
		owners, err := c.pages(r.ctx, managementBase+"organizations")
		if err != nil {
			return nil, err
		}
		if len(owners) == 0 {
			return nil, commandError("organization_required", "No accessible Organizations", 1)
		}
		for _, v := range owners {
			if validateDiscoveryResource(obj(v), "org") != nil {
				return nil, &APIError{Status: 200, Code: "invalid_response"}
			}
		}
		owner, err = r.selectItem(owners, "Choose Organization", o, true)
		if err != nil {
			return nil, err
		}
	}
	if validateDiscoveryResource(owner, "org") != nil {
		return nil, &APIError{Status: 200, Code: "invalid_response"}
	}
	if !o.NonInteractive {
		fmt.Fprintln(r.errOut, "API:", textValue(c.API), "Organization:", projectLabel(owner, o.Verbose))
		if name == "" {
			name, err = r.ask("App name:", o)
			if err != nil {
				return nil, err
			}
		}
		if slug == "" {
			slug, err = r.ask("App slug (optional):", o)
			if err != nil {
				return nil, err
			}
		}
	}
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 256 || slug != "" && !nameRE.MatchString(slug) {
		return nil, commandError("app_input_required", "Invalid App name or slug", 1)
	}
	input := object{"name": name}
	if slug != "" {
		input["slug"] = slug
	}
	path, key, body := managementBase+"organizations/"+str(owner["id"])+"/apps", uuid(), wire(input)
	for retry := false; ; retry = true {
		ack, err := c.request(r.ctx, "POST", path, body, key)
		if err == nil {
			o.App = "id:" + str(ack["app_id"])
			target, e := c.appTarget(r.ctx, o, nil, nil)
			a := obj(target["app"])
			if e == nil && a["organization_id"] == owner["id"] && a["name"] == name && (slug == "" || a["slug"] == slug) {
				target["production_id"] = ack["production_id"]
				return target, nil
			}
			return nil, commandError("app_create_unverified", "App creation acknowledged. Verify the result before retrying: aimount app info "+o.App, 1)
		}
		problem, ok := err.(*APIError)
		if !retry && (!ok || !problem.Unknown) {
			return nil, err
		}
		if !ok || !problem.Unknown || o.NonInteractive || r.confirmRetry(o, problem) != nil {
			return nil, commandError("app_create_unknown", "App creation outcome unknown. Check before trying again: aimount app list --org "+str(owner["slug"]), 1)
		}
	}
}

func (r *runner) createProject(c *Client, identity object, eligible []any, o Options) (object, error) {
	if obj(identity["authentication"])["project_create"] != true {
		if _, explicit := r.env["AIMOUNT_ACCESS_TOKEN"]; explicit {
			return nil, commandError("project_create_required", "AIMOUNT_ACCESS_TOKEN cannot create Projects. Use a token with project_create or unset it and run: "+o.suggest("auth login", ""), 1)
		}
		return nil, commandError("project_create_required", "To approve Project creation, run: "+o.suggest("auth login", ""), 1)
	}
	name, slug := o.ProjectName, o.ProjectSlug
	if o.NonInteractive && (name == "" || slug == "" || o.Organization == "") {
		return nil, commandError("project_input_required", "Provide --org, --name and --slug to create a Project", 1)
	}
	var owner object
	var err error
	if o.Organization != "" {
		id, e := c.organizationID(r.ctx, o, o.Organization)
		if e != nil {
			return nil, e
		}
		owner, err = c.request(r.ctx, "GET", "/v0/organizations/"+id, "", "")
	} else {
		if eligible == nil {
			eligible, err = c.creationOwners(r.ctx)
			if err != nil {
				return nil, err
			}
		}
		owner, err = r.selectItem(eligible, "Choose Organization", o, true)
	}
	if err != nil {
		return nil, err
	}
	if !canCreateProject(owner) {
		return nil, commandError("permission_denied", "Creating a Project requires an Owner or Administrator role. Check: "+o.suggest("org list", ""), 1)
	}
	if !o.NonInteractive {
		fmt.Fprintln(r.errOut, "Organization:", projectLabel(owner, o.Verbose))
	}
	if name == "" {
		name, err = r.ask("Project name:", o)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 256 {
		return nil, commandError("project_name_invalid", "Provide a nonblank Project name of at most 256 characters", 1)
	}
	if slug == "" {
		slug, err = r.askProjectSlug(name, o)
		if err != nil {
			return nil, err
		}
	}
	for {
		if !nameRE.MatchString(slug) {
			return nil, commandError("project_slug_invalid", "Provide a Project slug starting with a lowercase letter, using lowercase letters, digits or underscores (max 63)", 1)
		}
		project, err := r.submitProject(c, o, owner, name, slug)
		if err == nil {
			project["organization"] = fields(owner, "id", "slug", "name")
			return project, nil
		}
		a, ok := err.(*APIError)
		if !ok || o.NonInteractive || a.Unknown {
			return nil, err
		}
		switch {
		case a.Code == "slug_conflict" && a.Status == 409:
			slug, err = r.ask("Project slug already in use. Enter a different slug:", o)
		case a.Code == "slug_reserved" && a.Status == 400:
			slug, err = r.ask("Project slug is reserved. Enter a different slug:", o)
		default:
			return nil, err
		}
		if err != nil {
			return nil, err
		}
	}
}

func (r *runner) submitProject(c *Client, o Options, owner object, name, slug string) (object, error) {
	org := str(owner["id"])
	path, key, body := "/v0/organizations/"+org+"/projects", uuid(), wire(object{"name": name, "slug": slug})
	for retried := false; ; retried = true {
		project, err := c.request(r.ctx, "POST", path, body, key)
		if err == nil {
			if project["slug"] == slug && project["name"] == name {
				return project, nil
			}
			err = &APIError{Status: 201, Code: "invalid_response", Unknown: true}
		}
		list := o.suggest("project list --org "+str(owner["slug"]), "")
		a, ok := err.(*APIError)
		if !retried && (!ok || !a.Unknown) {
			if ok && a.Code == "permission_denied" {
				return nil, commandError(a.Code, "Cannot create a Project in "+projectLabel(owner, o.Verbose)+". Check your Owner or Administrator role with: "+o.suggest("org list", ""), 1)
			}
			if ok && a.Code == "slug_conflict" && o.NonInteractive {
				return nil, commandError(a.Code, "Project slug already in use. Choose another slug or check: "+list, 2)
			}
			return nil, err
		}
		// A refusal of a retry does not establish the first request's outcome.
		if !ok || !a.Unknown || o.NonInteractive || r.confirmRetry(o, a) != nil {
			return nil, &CommandError{Code: "project_create_unknown", Message: "Project creation outcome unknown. Check before trying again: " + list, Exit: 1, Details: object{"unknown": true, "organization_id": org, "slug": slug}}
		}
	}
}
func (r *runner) reviewPull(o Options, before map[string]pullEntry, after map[string]string) error {
	changes := map[string]string{}
	overwrite := false
	for path, entry := range before {
		content, exists := after[path]
		if !exists {
			changes[path] = "-"
		} else if pullHash([]byte(content)) != entry.Before {
			changes[path] = "~"
		} else {
			continue
		}
		overwrite = true
	}
	for path := range after {
		if _, exists := before[path]; !exists {
			changes[path] = "+"
		}
	}
	if o.Output != "json" {
		for _, path := range slices.Sorted(maps.Keys(changes)) {
			fmt.Fprintln(r.errOut, changes[path], textValue(path))
		}
	}
	if overwrite {
		return r.confirm("Local edits will be overwritten or deleted. Update these files?", o, o.Yes)
	}
	return nil
}
