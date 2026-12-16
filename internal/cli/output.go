package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func printText(out io.Writer, result Result, o Options) {
	value := obj(result.Value)
	line := func(label string, value any) {
		if value != nil && value != "" {
			fmt.Fprintf(out, "%s: %s\n", label, textValue(fmt.Sprint(value)))
		}
	}
	context := func(target object) {
		line("API", target["api"])
		project := obj(target["project"])
		if project != nil {
			line("Project organization", project["organization_id"])
			line("Project", projectLabel(project, o.Verbose || result.Command == "project create"))
		}
	}
	account := func() {
		principal := obj(obj(value["identity"])["principal"])
		name := str(principal["display_name"])
		if strings.TrimSpace(name) == "" {
			name = str(principal["user_id"])
		} else if o.Verbose {
			name += " [" + str(principal["user_id"]) + "]"
		}
		line("Account", name)
		line("Credential", value["credential_source"])
	}
	permissions := func() {
		identity := obj(value["identity"])
		line("App credentials", hasAppCredentials(identity))
		auth := obj(identity["authentication"])
		line("Model credentials", auth["model_credentials"] == true)
		line("Create Projects", auth["project_create"] == true)
	}
	switch result.Command {
	case "auth login":
		line("API", value["api"])
		account()
		permissions()
		if org := obj(value["organization"]); org != nil {
			line("Organization", projectLabel(org, o.Verbose))
		}
		fmt.Fprintln(out, "Signed in.")
		line("Next", result.Next)
	case "auth logout":
		fmt.Fprintln(out, "Local authorization removed. Server PATs were not revoked.")
		line("API", value["api"])
	case "org switch":
		line("API", value["api"])
		organization := obj(value["organization"])
		line("Organization", projectLabel(organization, o.Verbose))
	case "project create":
		context(value)
		fmt.Fprintln(out, "Project created. To link this directory:", o.suggest("link id:"+str(obj(value["project"])["id"]), ""))
	case "org list", "project list":
		orgs := result.Command == "org list"
		selected := value["saved_project"]
		label := "STATUS"
		if orgs {
			selected = value["organization_id"]
			label = "ROLE"
		} else {
			line("Organization", value["organization_id"])
		}
		items := objects(value["items"])
		if len(items) == 0 {
			if orgs {
				fmt.Fprintln(out, "No accessible Organizations.")
			} else {
				fmt.Fprintln(out, "No active Projects found.")
			}
			return
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		columns := " \tSLUG\tNAME\t" + label
		if o.Verbose {
			columns += "\tID"
		}
		fmt.Fprintln(table, columns)
		for _, item := range items {
			mark := " "
			if item["id"] == selected {
				mark = "*"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s", mark, textValue(str(item["slug"])), textValue(str(item["name"])), textValue(str(item[strings.ToLower(label)])))
			if o.Verbose {
				fmt.Fprint(table, "\t", textValue(str(item["id"])))
			}
			fmt.Fprintln(table)
		}
		table.Flush()
	case "unlink":
		if value["unlinked"] == true {
			fmt.Fprintln(out, "Project binding removed. Remote resources were not changed.")
		} else {
			fmt.Fprintln(out, "Directory already unlinked.")
		}
	case "link":
		context(value)
		fmt.Fprintln(out, "Project linked.")
		project := str(obj(value["project"])["id"])
		line("Review local changes", o.suggest("apply", project))
		line("Download saved configuration", o.suggest("pull", project))
	case "status":
		account()
		project := obj(value["project"])
		if value["organization_id"] != project["organization_id"] {
			line("Browsing organization", value["organization_id"])
		}
		context(value)
		line("Directory", displayPath(str(value["dir"])))
		permissions()
		fmt.Fprintln(out, "\n✓ Signed in")
		id := str(project["id"])
		switch {
		case id == "":
			fmt.Fprintln(out, "○ No Project selected")
		case o.Project != "":
			fmt.Fprintln(out, "✓ Project selected by override (binding unchanged)")
			if saved := str(value["saved_project"]); saved != "" && saved != id {
				line("Directory bound to", saved)
			}
		default:
			fmt.Fprintln(out, "✓ Project linked")
		}
		found, err := stackPresent(o.Root)
		switch {
		case os.IsNotExist(err):
			fmt.Fprintln(out, "○ Stack directory does not exist")
			line("Next", "Create the directory or choose an existing one with --dir.")
			return
		case err != nil:
			fmt.Fprintln(out, "○ Cannot inspect Stack configuration")
			line("Next", "Check the directory and its permissions before continuing.")
			return
		case found:
			fmt.Fprintln(out, "✓ Stack configuration found")
		default:
			fmt.Fprintln(out, "○ No Stack configuration found")
		}
		switch {
		case id == "":
			line("Next", o.suggest("link", ""))
		case found:
			line("Next", o.suggest("plan", id))
		default:
			line("Next", o.suggest("pull", id))
		}
	case "model info", "model test", "model replace-key":
		line("Project", projectLabel(result.Project, o.Verbose))
		printModel(out, result.Command, value, o)
	case "app info":
		context(value)
		line("App", value["selector"])
		line("App ID", value["app_id"])
	case connect:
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
		line("App", value["app_id"])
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
	case "plan":
		target := obj(value["target"])
		context(target)
		plan := obj(value["plan"])
		fmt.Fprint(out, semantic(plan, o.Verbose))
		if len(list(plan["changes"])) == 0 {
			fmt.Fprintln(out, "Everything is up to date.")
			return
		}
		projectID := str(obj(target["project"])["id"])
		for _, change := range objects(plan["changes"]) {
			if change["operation"] == "DELETE" {
				line("Only if deletion is intended", o.suggest("apply --prune", projectID))
				return
			}
		}
		line("Next", o.suggest("apply", projectID))
	case "apply":
		context(obj(value["target"]))
		if value["changed"] == true {
			fmt.Fprintln(out, "Stack applied.")
		} else {
			fmt.Fprintln(out, "Everything is up to date.")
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
		context(value)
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
		case "CREATE", "+", "Signed", "Pulled":
			color = "32"
		case "UPDATE", "~", "Warning:", "CREDENTIAL", "RESTORE", "ARCHIVE":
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
