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
func (o Options) suggest(command string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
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
	return o.suggest(strings.TrimSpace("link " + selector))
}

func (o Options) relinkHint() string {
	// Do not infer the installation from an incomplete or damaged binding.
	if o.API == "" {
		return o.suggest("link <org>/<app> --api-url <url>")
	}
	return o.linkHint(o.API, "<org>/<app>")
}
func resourceLabel(resource object, verbose bool) string {
	name, slug, id := str(resource["name"]), str(resource["slug"]), str(resource["id"])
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
func writeEnvironmentTarget(out io.Writer, target object, verbose bool) {
	row(out, "API", str(target["api"]))
	row(out, "Organization", resourceLabel(obj(target["organization"]), verbose))
	row(out, "App", resourceLabel(obj(target["app"]), verbose))
	row(out, "Environment", resourceLabel(obj(target["environment"]), true))
}

func printText(out io.Writer, result Result, o Options) {
	value := obj(result.Value)
	line := func(label string, value any) {
		if value != nil && value != "" {
			fmt.Fprintf(out, "%s: %s\n", label, textValue(fmt.Sprint(value)))
		}
	}
	context := func(target object) {
		if api := str(target["api"]); api != defaultAPI || o.Verbose {
			row(out, "API", api)
		}
	}
	account := func() {
		principal := obj(obj(value["identity"])["principal"])
		if principal["type"] == "automation" {
			row(out, "Automation Token", str(principal["token_id"]))
			row(out, "Scope", str(principal["organization_slug"])+"/"+str(principal["app_slug"])+" / "+str(principal["environment_slug"]))
			return
		}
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
		row(out, "Create Apps", fmt.Sprint(auth["app_create"] == true))
		if m := obj(auth["management"]); m != nil {
			row(out, "App", str(m["app"]))
			row(out, "Usage", fmt.Sprint(m["usage"] == true))
			r := obj(m["resources"])
			for _, key := range append(developmentLevels, developmentFlags...) {
				if v, ok := r[key]; ok {
					row(out, key, fmt.Sprint(v))
				}
			}
		}
	}
	switch result.Command {
	case "operation status", "operation wait":
		line("Operation", value["id"])
		line("Status", value["status"])
		if value["status"] == "awaiting_approval" {
			line("Review in Console", value["approval_url"])
			line("Expires", value["expires_at"])
		}
		line("Result", value["result_id"])
	case "auth revoke-current":
		fmt.Fprintln(out, "Token revoked. Unset AIMOUNT_ACCESS_TOKEN in your shell.")
	case "automation-token list":
		for _, v := range value["items"].([]any) {
			m := obj(v)
			line(str(m["id"]), str(m["display_name"])+" ("+str(m["status"])+")")
		}
	case "automation-token create", "automation-token rotate", "automation-token edit", "automation-token revoke":
		line("Automation Token", value["id"])
		line("Status", value["status"])
		if value["delivered"] == true {
			fmt.Fprintln(out, "One-time token delivered.")
		}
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
	case "app list":
		context(value)
		saved := ""
		if value["api"] == value["saved_api"] {
			saved = str(value["saved_app"])
		}
		items := list(value["items"])
		var b strings.Builder
		owners := writeApps(&b, groupedApps(items), saved, o.Verbose, -1)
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
			row(out, "Organization", resourceLabel(obj(value["organization"]), o.Verbose))
			row(out, "App", resourceLabel(app, o.Verbose))
			if env := obj(value["environment"]); env != nil {
				row(out, "Environment", resourceLabel(env, o.Verbose))
			}
			row(out, "Stack", stackPath(o.Root, o.Verbose))
			if result.Command == "link" {
				fmt.Fprintln(out, "App linked.")
			}
			if result.Command == "status" {
				permissions()
			}
			return
		}
		context(value)
		permissions()
		line("Next", o.linkHint(result.API, ""))
	case "storage list", "storage info", "storage ls", "storage download", "storage search", "storage sync", "storage upload", "storage mv", "storage rm", "storage delete":
		printStorage(out, value)
	case "agent test", "agent status", "agent stop":
		fmt.Fprintln(out, value["status"], value["session_id"])
		if value["reason"] != nil {
			fmt.Fprintln(out, value["reason"])
		}
		if value["text"] != nil {
			fmt.Fprintln(out, textValue(str(value["text"])))
		}
	case "model catalog":
		printCatalog(out, value)
	case "model sample":
		fmt.Fprint(out, yamlString(value))
	case "model info", "model test", "model probe", "model replace-key":
		if result.Command == "model info" {
			row(out, "API", result.API)
			line("App", value["app_id"])
			line("Environment", value["environment_id"])
		}
		printModel(out, result.Command, value, o)
	case "app info", "app create":
		context(value)
		if result.Command == "app create" {
			fmt.Fprintln(out, "App created.")
		}
		org, app := obj(value["organization"]), obj(value["app"])
		row(out, "Organization", resourceLabel(org, o.Verbose))
		row(out, "App", resourceLabel(app, o.Verbose))
		if result.Command == "app create" {
			line("Next", o.linkHint(result.API, str(org["slug"])+"/"+str(app["slug"])))
		}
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
		writeEnvironmentTarget(out, obj(value["target"]), o.Verbose)
		writeEnvironmentPlan(out, obj(value["plan"]))
	case "apply":
		if value["changed"] == true {
			fmt.Fprintln(out, "  ✓ Stack applied")
		} else {
			fmt.Fprintln(out, "  ✓ No changes. Your Stack is up to date.")
		}
		if o.Verbose {
			for _, resource := range objects(value["changes"]) {
				fmt.Fprintf(out, "  %s %s %s\n", textValue(str(resource["operation"])), textValue(str(resource["kind"])), textValue(str(resource["slug"])))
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
