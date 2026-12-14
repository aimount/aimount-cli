package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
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
func (c *Client) orgID(ctx context.Context, selector string) (string, error) {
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
	return "", commandError("organization_not_found", "Organization not found. Run 'aimount org list'.", 1)
}
func (c *Client) projectID(ctx context.Context, selector, organization string) (string, error) {
	if id, ok := strings.CutPrefix(selector, "id:"); ok && idValid(id, "prj") {
		return id, nil
	}
	if org, slug, pair := strings.Cut(selector, "/"); pair {
		id, err := c.orgID(ctx, org)
		if err != nil {
			return "", err
		}
		organization, selector = id, slug
	}
	if organization == "" {
		return "", commandError("organization_required", "Run 'aimount org switch' or specify org/project", 1)
	}
	items, err := c.pages(ctx, "/v0/organizations/"+organization+"/projects")
	if err != nil {
		return "", err
	}
	for _, item := range objects(items) {
		if item["slug"] == selector {
			return str(item["id"]), nil
		}
	}
	return "", commandError("project_not_found", "Project not found. Run 'aimount project list' in the selected Organization.", 1)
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
		fmt.Fprintf(r.errOut, "API: %s\nProject: %s (%s)\nDirectory: %s\n", textValue(api), textValue(str(project["name"])), textValue(str(project["id"])), textValue(o.Root))
		for _, path := range slices.Sorted(maps.Keys(changes)) {
			fmt.Fprintln(r.errOut, changes[path], textValue(path))
		}
	}
	if overwrite {
		return r.confirm("Local edits will be overwritten or deleted. Update these files?", o, o.Yes)
	}
	return nil
}
