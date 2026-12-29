package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"
)

// Keep labels readable without allowing terminal escapes or forged output lines.
func textValue(value string) string {
	var out strings.Builder
	for _, r := range value {
		if unicode.IsControl(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func displayPath(path string) string {
	if path == "" {
		return ""
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	return textValue(path)
}

// Use only validated command words and IDs, never the original argv or credentials.
func (o Options) suggest(command, project string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	// A local binding already selects this Project. Pin one-off overrides by ID.
	if project != "" && (o.Project != "" || o.Verbose) {
		command += " --project id:" + project
	}
	if o.API != "" {
		command += " --api-url " + quote(o.API)
	}
	if dir := o.ExplicitDir; dir != "" {
		// A display escape inside shell quotes would select a different directory.
		if textValue(dir) != dir {
			return command + " (supply the original --dir manually)"
		}
		command += " --dir " + quote(dir)
	}
	return "aimount " + command
}

// Account commands ignore directory bindings, but link uses the directory API by default.
func (o Options) linkHint(api, selector string) string {
	o.API = api
	return o.suggest(strings.TrimSpace("link "+selector), "")
}

func (o Options) relinkHint() string {
	// Do not infer the installation from an incomplete or damaged binding.
	if o.API == "" {
		return o.suggest("link <org>/<project> --api-url <url>", "")
	}
	return o.linkHint(o.API, "<org>/<project>")
}

// Keep routine hints readable; only recovery and verbose output need immutable IDs.
func (o Options) next(command string, project object) string {
	if o.Verbose {
		return o.suggest(command, str(project["id"]))
	}
	if o.Project != "" {
		command += " --project " + qualifiedName(project)
	}
	return o.suggest(command, "")
}

func projectLabel(project object, verbose bool) string {
	name, slug, id := str(project["name"]), str(project["slug"]), str(project["id"])
	if name == "" {
		name = slug
	} else if slug != "" && name != slug {
		name += " (" + slug + ")"
	}
	if name == "" {
		return textValue(id)
	}
	if verbose && id != "" {
		name += " [" + id + "]"
	}
	return textValue(name)
}

func stackPath(root string, verbose bool) string {
	if !verbose {
		if cwd, err := os.Getwd(); err == nil {
			if rel, err := filepath.Rel(cwd, root); err == nil {
				if rel == "." {
					return rel
				}
				if rel != ".." && !strings.HasPrefix(rel, "../") {
					return textValue("./" + rel)
				}
			}
		}
	}
	return displayPath(root)
}

func row(out io.Writer, label, value string) {
	if value != "" {
		fmt.Fprintf(out, "  %-14s %s\n", label, textValue(value))
	}
}
func writeTarget(out io.Writer, api string, project object, o Options) {
	if api != defaultAPI || o.Verbose {
		row(out, "API", api)
	}
	if project != nil {
		row(out, "Organization", projectLabel(obj(project["organization"]), o.Verbose))
		row(out, "Project", projectLabel(project, o.Verbose))
	} else if o.Command == "status" {
		row(out, "Project", "Not linked")
	}
	if slices.Contains([]string{"plan", "apply", "pull", "link", "status"}, o.Command) {
		row(out, "Stack", stackPath(o.Root, o.Verbose))
	}
}
func (result Result) writeStackTarget(out io.Writer, o Options) {
	writeTarget(out, result.API, result.Project, o)
	fmt.Fprint(out, result.OverrideWarning)
}

func qualifiedName(project object) string {
	return str(obj(project["organization"])["slug"]) + "/" + str(project["slug"])
}

func targetWarning(api, bound, linked string, project object) string {
	var out strings.Builder
	fmt.Fprintln(&out, "\n  ! Target differs from the linked project.")
	if bound != api {
		if bound == "" {
			bound = "Unknown (relink required)"
		}
		row(&out, "Linked API", bound)
		row(&out, "Target API", api)
	}
	row(&out, "Linked project", linked)
	row(&out, "Target project", qualifiedName(project))
	return out.String()
}

func printText(out io.Writer, result Result, o Options) {
	value := obj(result.Value)
	line := func(label string, value any) {
		if value != nil && value != "" {
			fmt.Fprintf(out, "%s: %s\n", label, textValue(fmt.Sprint(value)))
		}
	}
	context := func(target object) {
		writeTarget(out, str(target["api"]), obj(target["project"]), o)
	}
	account := func() {
		principal := obj(obj(value["identity"])["principal"])
		name := str(principal["display_name"])
		if strings.TrimSpace(name) == "" {
			name = str(principal["user_id"])
		} else if o.Verbose {
			name += " [" + str(principal["user_id"]) + "]"
		}
		row(out, "Account", name)
		if o.Verbose {
			row(out, "Credential", str(value["credential_source"]))
		}
	}
	permissions := func() {
		if !o.Verbose {
			return
		}
		auth := obj(obj(value["identity"])["authentication"])
		fmt.Fprintln(out, "\n  Token permissions")
		if m := obj(auth["management"]); m != nil {
			row(out, "Create Apps", fmt.Sprint(auth["app_create"] == true))
			row(out, "App", str(m["app"]))
			row(out, "Usage", fmt.Sprint(m["usage"] == true))
			r := obj(m["resources"])
			for _, key := range append(developmentLevels, developmentFlags...) {
				if v, ok := r[key]; ok {
					row(out, key, fmt.Sprint(v))
				}
			}
			return
		}
		for _, p := range []struct{ key, label string }{{"app_credentials", "Manage App credentials"}, {"model_credentials", "Manage Model credentials"}, {"project_create", "Create Projects"}} {
			mark := "–"
			if auth[p.key] == true {
				mark = "✓"
			}
			fmt.Fprintln(out, " ", mark, p.label)
		}
	}
	switch result.Command {
	case "dev":
		line("App", value["app_id"])
		line("Personal", value["environment_id"])
	case "render":
		fmt.Fprint(out, yamlString(value))
	case "generate":
		verb := "Generated"
		if o.Check {
			verb = "Checked"
		}
		for _, name := range value["files"].([]string) {
			line(verb, name)
		}
	case "version":
		fmt.Fprintln(out, "aimount", textValue(str(value["version"])))
	case "auth login":
		account()
		context(value)
		permissions()
		fmt.Fprintln(out, "✓ Signed in.")
		line("Next", result.Next)
	case "auth logout":
		switch value["revocation"] {
		case "revoked":
			fmt.Fprintln(out, "Saved CLI session revoked and removed.")
		case "invalid":
			fmt.Fprintln(out, "Invalid saved authorization removed.")
		default:
			fmt.Fprintln(out, "No saved CLI session.")
		}
		context(value)
	case "project create":
		context(value)
		fmt.Fprintln(out, "\n  ✓ Project created")
		line("Next", o.linkHint(result.API, qualifiedName(obj(value["project"]))))
	case "app list":
		context(value)
		saved := ""
		if value["api"] == value["saved_api"] {
			saved = str(value["saved_app"])
		}
		items := list(value["items"])
		var b strings.Builder
		owners := writeProjects(&b, groupedProjects(items), saved, o.Verbose, -1)
		if owners == 0 {
			fmt.Fprintln(out, "No active Apps.")
			return
		}
		fmt.Fprint(out, b.String())
		fmt.Fprintf(out, "\n  %d App", len(items))
		if len(items) != 1 {
			fmt.Fprint(out, "s")
		}
		if owners > 1 {
			fmt.Fprintf(out, " · %d organizations", owners)
		}
		fmt.Fprintln(out)
	case "project list":
		context(value)
		saved := ""
		if value["api"] == value["saved_api"] {
			saved = str(value["saved_project"])
		}
		fmt.Fprint(out, projectListText(list(value["items"]), saved, o.Verbose))
	case "org list":
		context(value)
		if len(list(value["items"])) == 0 {
			fmt.Fprintln(out, "No accessible Organizations. Ask for an invitation in Aimount Console.")
			return
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprint(table, "  SLUG\tNAME\tROLE")
		if o.Verbose {
			fmt.Fprint(table, "\tID")
		}
		fmt.Fprintln(table)
		for _, item := range objects(value["items"]) {
			fmt.Fprintf(table, "  %s\t%s\t%s", textValue(str(item["slug"])), textValue(str(item["name"])), textValue(str(item["role"])))
			if o.Verbose {
				fmt.Fprint(table, "\t", textValue(str(item["id"])))
			}
			fmt.Fprintln(table)
		}
		table.Flush()
	case "unlink":
		if value["unlinked"] == true {
			fmt.Fprintln(out, "Directory binding removed. Remote resources were not changed.")
		} else {
			fmt.Fprintln(out, "Directory already unlinked.")
		}
	case "link", "status":
		if result.Command == "status" {
			account()
		}
		if app := obj(value["app"]); app != nil {
			if value["override"] == true {
				fmt.Fprintln(out, "  One-time App override (binding unchanged)")
				if value["saved_api"] != result.API {
					row(out, "Linked API", str(value["saved_api"]))
				}
			}
			if result.API != defaultAPI || o.Verbose {
				row(out, "API", result.API)
			}
			row(out, "Organization", projectLabel(obj(value["organization"]), o.Verbose))
			row(out, "App", projectLabel(app, o.Verbose))
			if env := obj(value["environment"]); env != nil {
				row(out, "Environment", projectLabel(env, o.Verbose))
			}
			row(out, "Stack", stackPath(o.Root, o.Verbose))
			if result.Command == "link" {
				fmt.Fprintln(out, "App linked.")
			}
			return
		}
		context(value)
		project := obj(value["project"])
		id := str(project["id"])
		if result.Command == "link" {
			fmt.Fprintln(out, "\n  ✓ Project linked.")
		} else {
			if o.Project != "" {
				fmt.Fprintln(out, "  Project selected by override (binding unchanged)")
			}
			fmt.Fprint(out, result.OverrideWarning)
			permissions()
		}
		fmt.Fprintln(out)
		found, err := stackPresent(o.Root)
		switch {
		case os.IsNotExist(err):
			line("Next", "Create the directory or choose an existing one with --dir.")
		case err != nil:
			line("Next", "Check the directory and its permissions before continuing.")
		case id == "":
			line("Next", o.suggest("link", ""))
		case found:
			line("Next", o.next("plan", project))
		default:
			line("Next", o.next("pull", project))
		}
	case "model info", "model test", "model replace-key":
		if result.Command == "model info" {
			row(out, "API", result.API)
			line("App", value["app_id"])
			line("Environment", value["environment_id"])
		}
		printModel(out, result.Command, value, o)
	case "app info", "app create":
		if result.Command == "app create" {
			fmt.Fprintln(out, "App created.")
		}
		if app := obj(value["app"]); app != nil {
			row(out, "Organization", projectLabel(obj(value["organization"]), o.Verbose))
			row(out, "App", projectLabel(app, o.Verbose))
			return
		}
		context(value)
		line("App", value["selector"])
		line("App ID", value["app_id"])
	case connect:
		line("Channel", value["channel"])
		if o.Verbose {
			line("App", value["app_id"])
			line("API key ID", value["api_key_id"])
			line("Webhook signing secret ID", value["webhook_secret_id"])
		}
		if len(list(value["api_key_scopes"])) > 0 {
			line("API key scope", quotaWriteScope)
		}
		switch {
		case value["changed"] != true:
			fmt.Fprintln(out, "No changes needed.")
		case value["delivery"] == "file" && o.SecretFile != "":
			fmt.Fprintln(out, "Backend settings saved to", displayPath(o.SecretFile))
		default:
			line("Settings delivered to", value["delivery"])
		}
	case "app api-key create", "app webhook-secret create", "app api-key revoke", "app webhook-secret revoke":
		line("Channel", value["channel"])
		line("App", value["app_id"])
		if value["environment_id"] != nil {
			line("Environment", value["environment_id"])
		}
		line("Credential ID", value["id"])
		line("Name", value["name"])
		if len(list(value["scopes"])) > 0 {
			line("Scope", quotaWriteScope)
		}
		if value["revoked"] == true {
			fmt.Fprintln(out, "Credential revoked.")
		} else {
			line("One-time value delivered to", value["delivery"])
		}
	case "app api-key list", "app webhook-secret list":
		line("Channel", value["channel"])
		if value["environment_id"] != nil {
			line("Environment", value["environment_id"])
		} else {
			writeTarget(out, result.API, result.Project, o)
		}
		line("App", value["app_id"])
		items, _ := value["items"].([]object)
		if len(items) == 0 {
			fmt.Fprintln(out, "No credentials found.")
			return
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		if result.Command == "app api-key list" {
			fmt.Fprintln(table, "ID\tNAME\tCREATED\tEXPIRES\tREVOKED\tSCOPES")
			for _, item := range items {
				scope := "-"
				if len(list(item["scopes"])) > 0 {
					scope = quotaWriteScope
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", item["id"], item["name"], item["created_at"], str(item["expires_at"]), str(item["revoked_at"]), scope)
			}
		} else {
			fmt.Fprintln(table, "ID\tNAME\tCREATED")
			for _, item := range items {
				fmt.Fprintf(table, "%s\t%s\t%s\n", item["id"], item["name"], item["created_at"])
			}
		}
		table.Flush()
	case "env diff":
		writeComparison(out, value)
	case "env merge":
		fmt.Fprintln(out, "Merge complete.")
		for _, v := range objects(value["unconfigured"]) {
			fmt.Fprintln(out, "Configure the provider key in the target Environment:", v["slug"], v["target"])
		}
	case "plan":
		target := obj(value["target"])
		if target["environment"] != nil {
			writeEnvironmentPlan(out, obj(value["plan"]))
			return
		}
		result.writeStackTarget(out, o)
		plan := obj(value["plan"])
		fmt.Fprint(out, semantic(plan, o.Verbose))
		if len(list(plan["changes"])) == 0 {
			return
		}
		project := obj(target["project"])
		if o.API == "" && result.API != "" && result.API != defaultAPI && len(list(plan["required_secrets"])) > 0 {
			fmt.Fprintln(out, "  Verify the API before supplying provider keys from the environment.")
			o.API = result.API
		}
		for _, change := range objects(plan["changes"]) {
			if change["operation"] == "DELETE" {
				line("Only if deletion is intended", o.next("apply --prune", project))
				return
			}
		}
		line("Next", o.next("apply", project))
	case "apply":
		if value["changed"] == true {
			fmt.Fprintln(out, "  ✓ Stack applied")
			if summary := appliedSummary(objects(value["resources"])); summary != "" {
				fmt.Fprintln(out, "   ", summary)
			}
		} else {
			fmt.Fprintln(out, "  ✓ No changes. Your Stack is up to date.")
		}
		if o.Verbose {
			for _, resource := range objects(value["resources"]) {
				fmt.Fprintf(out, "  %s %s %s\n", textValue(str(resource["operation"])), textValue(str(resource["kind"])), textValue(str(resource["id"])))
			}
		}
		line("Next", result.Next)
	case "pull":
		if value["recovered"] == true {
			fmt.Fprintln(out, "Local pull recovery complete. No remote changes made.")
			return
		}
		files, _ := value["files"].([]string)
		fmt.Fprintf(out, "Pulled %d managed files.\n", len(files))
		for _, file := range files {
			fmt.Fprintln(out, "  "+textValue(file))
		}
	}
}

// Color only known status prefixes, never the contents of user-supplied values.
type colorOutput struct{ io.Writer }

func terminalOutput(w io.Writer) io.Writer {
	if f, ok := w.(*os.File); ok && isTerminal(f) {
		return colorOutput{w}
	}
	return w
}
func (w colorOutput) Write(p []byte) (int, error) {
	lines := strings.Split(string(p), "\n")
	for i, line := range lines {
		word, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		var color string
		switch word {
		case "CREATE", "+", "✓", "Signed", "Pulled":
			color = "32"
		case "UPDATE", "~", "!", "Warning:", "CREDENTIAL", "RESTORE", "ARCHIVE":
			color = "33"
		case "DELETE", "-", "Error:":
			color = "31"
		case "Directory:", "Credential:", "API:", "Next:":
			color = "2"
		default:
			continue
		}
		lines[i] = "\033[" + color + "m" + line + "\033[0m"
	}
	if _, err := io.WriteString(w.Writer, strings.Join(lines, "\n")); err != nil {
		return 0, err
	}
	return len(p), nil
}
