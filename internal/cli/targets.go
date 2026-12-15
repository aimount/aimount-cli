package cli

import (
	"context"
	"fmt"
	"maps"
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
	return validSelector(s, "prj")
}
func (c *Client) orgID(ctx context.Context, o Options, selector string) (string, error) {
	if id, ok := strings.CutPrefix(selector, "id:"); ok && idValid(id, "org") {
		return id, nil
	}
	items, err := c.pages(ctx, "/v0/organizations")
	if err != nil {
		return "", err
	}
	for _, item := range objects(items) {
		if item["slug"] == selector {
			return str(item["id"]), nil
		}
	}
	return "", commandError("organization_not_found", "Organization not found. Run: "+o.suggest("org list", ""), 1)
}

func (c *Client) projects(ctx context.Context, o Options, organization string) ([]any, error) {
	items, err := c.pages(ctx, "/v0/organizations/"+organization+"/projects")
	if a, ok := err.(*APIError); ok && (a.Status == 403 || a.Status == 404) {
		return nil, fmt.Errorf("%w. Check access to %s with %s or run %s", a, organization, o.suggest("org list", ""), o.suggest("org switch", ""))
	}
	return items, err
}

// An ID or directory binding alone says nothing about the owning Organization.
type projectTarget struct {
	id, organization string
}

func (c *Client) resolveProject(ctx context.Context, o Options, organization string) (projectTarget, error) {
	selector := o.Project
	if id, ok := strings.CutPrefix(selector, "id:"); ok && idValid(id, "prj") {
		return projectTarget{id: id}, nil
	}
	if org, slug, pair := strings.Cut(selector, "/"); pair {
		id, err := c.orgID(ctx, o, org)
		if err != nil {
			return projectTarget{}, err
		}
		organization, selector = id, slug
	}
	if organization == "" {
		return projectTarget{}, commandError("organization_required", "Specify org/project or run: "+o.suggest("org switch", ""), 1)
	}
	items, err := c.projects(ctx, o, organization)
	if err != nil {
		return projectTarget{}, err
	}
	for _, item := range objects(items) {
		if item["slug"] == selector {
			return projectTarget{id: str(item["id"]), organization: organization}, nil
		}
	}
	return projectTarget{}, commandError("project_not_found", "Project "+selector+" not found or unavailable in "+organization+". Run: "+o.suggest("project list --org id:"+organization, ""), 1)
}

func (r *runner) createProject(c *Client, identity object, org string, o Options) (object, error) {
	if !idValid(org, "org") {
		return nil, commandError("organization_required", "Specify --org or run: "+o.suggest("org switch", ""), 1)
	}
	if obj(identity["authentication"])["project_create"] != true {
		if _, explicit := r.env["AIMOUNT_ACCESS_TOKEN"]; explicit {
			return nil, commandError("project_create_required", "AIMOUNT_ACCESS_TOKEN cannot create Projects. Use a token with project_create or unset it and run: "+o.suggest("auth login", ""), 1)
		}
		return nil, commandError("project_create_required", "To approve Project creation, run: "+o.suggest("auth login", ""), 1)
	}
	name, slug := o.ProjectName, o.ProjectSlug
	if o.NonInteractive && (name == "" || slug == "") {
		return nil, commandError("project_input_required", "Provide --name and --slug to create a Project", 1)
	}
	var err error
	if name == "" {
		name, err = r.ask("Project name in "+org+":", o)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 256 {
		return nil, commandError("project_name_invalid", "Provide a nonblank Project name of at most 256 characters", 1)
	}
	if slug == "" {
		slug, err = r.ask("Project slug:", o)
		if err != nil {
			return nil, err
		}
	}
	if !nameRE.MatchString(slug) {
		return nil, commandError("project_slug_invalid", "Provide a Project slug starting with a lowercase letter, using lowercase letters, digits or underscores (max 63)", 1)
	}
	path, key, body := "/v0/organizations/"+org+"/projects", uuid(), wire(object{"name": name, "slug": slug})
	for retried := false; ; retried = true {
		project, err := c.request(r.ctx, "POST", path, body, key)
		if err == nil {
			if project["slug"] == slug && project["name"] == name {
				return project, nil
			}
			err = &APIError{Status: 201, Code: "invalid_response", Unknown: true}
		}
		list := o.suggest("project list --org id:"+org, "")
		a, ok := err.(*APIError)
		if !retried && (!ok || !a.Unknown) {
			if ok && a.Code == "permission_denied" {
				return nil, commandError(a.Code, "Cannot create a Project in "+org+". Check your Owner or Administrator role with: "+o.suggest("org list", ""), 1)
			}
			if ok && a.Code == "slug_conflict" {
				return nil, commandError(a.Code, "Project slug already in use in "+org+". Choose another slug or check: "+list, 2)
			}
			return nil, err
		}
		// A refusal of a retry does not establish the first request's outcome.
		if !ok || !a.Unknown || o.NonInteractive || r.confirmRetry(o, a) != nil {
			return nil, &CommandError{Code: "project_create_unknown", Message: "Project creation outcome unknown. Check before trying again: " + list, Exit: 1, Details: object{"unknown": true, "organization_id": org, "slug": slug}}
		}
	}
}

func (r *runner) reviewPull(o Options, api string, project object, before map[string]pullEntry, after map[string]string) error {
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
	if len(changes) > 0 && o.Output != "json" {
		fmt.Fprintf(r.errOut, "API: %s\nProject: %s (%s)\nDirectory: %s\n", textValue(api), textValue(str(project["name"])), textValue(str(project["id"])), displayPath(o.Root))
		for _, path := range slices.Sorted(maps.Keys(changes)) {
			fmt.Fprintln(r.errOut, changes[path], textValue(path))
		}
	}
	if overwrite {
		return r.confirm("Local edits will be overwritten or deleted. Update these files?", o, o.Yes)
	}
	return nil
}
