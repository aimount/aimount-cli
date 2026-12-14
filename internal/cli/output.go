package cli

import (
	"fmt"
	"io"
	"os"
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

func printText(out io.Writer, result Result) {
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
			line("Project", str(project["name"])+" ("+str(project["id"])+")")
		}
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
		line("Account", obj(obj(value["identity"])["principal"])["user_id"])
		line("Credential", value["credential_source"])
		permissions()
		if result.Command == "auth login" {
			if org := obj(value["organization"]); org != nil {
				line("Organization", str(org["name"])+" ("+str(org["id"])+")")
				fmt.Fprintln(out, "Signed in. Use 'aimount link' to select a Project.")
			} else {
				fmt.Fprintln(out, "Signed in.")
			}
		}
	case "auth logout":
		fmt.Fprintln(out, "Local authorization removed. Server PATs were not revoked.")
		line("API", value["api"])
	case "org switch":
		line("API", value["api"])
		organization := obj(value["organization"])
		line("Organization", str(organization["name"])+" ("+str(organization["id"])+")")
	case "project create":
		context(value)
		line("Organization", value["organization_id"])
		fmt.Fprintf(out, "Project created. To link this directory: aimount link id:%s\n", textValue(str(obj(value["project"])["id"])))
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
		fmt.Fprintln(table, " \tSLUG\tNAME\tID\t"+label)
		for _, item := range items {
			mark := " "
			if item["id"] == selected {
				mark = "*"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", mark, textValue(str(item["slug"])), textValue(str(item["name"])), textValue(str(item["id"])), textValue(str(item[strings.ToLower(label)])))
		}
		table.Flush()
	case "unlink":
		if value["unlinked"] == true {
			fmt.Fprintln(out, "Project binding removed. Remote resources were not changed.")
		} else {
			fmt.Fprintln(out, "Directory already unlinked.")
		}
	case "link", "status":
		context(value)
		line("Account", obj(obj(value["identity"])["principal"])["user_id"])
		line("Organization", value["organization_id"])
		line("Directory", value["dir"])
		if result.Command == "status" {
			permissions()
		}
		line("Credential", value["credential_source"])
		if result.Command == "link" {
			fmt.Fprintln(out, "Project linked. Next: aimount plan to review local configuration, or aimount pull to download it.")
		} else if value["project"] == nil {
			fmt.Fprintln(out, "No Project selected. Run 'aimount link'.")
		}
	case "model info", "model status", "model test", "model replace-key":
		printModel(out, result.Command, value)
	case "app info":
		context(value)
		line("App", value["selector"])
		line("App ID", value["app_id"])
	case connect:
		line("App", value["app_id"])
		line("API key ID", value["api_key_id"])
		line("Webhook signing secret ID", value["webhook_secret_id"])
		if value["changed"] == true {
			line("Settings delivered to", value["delivery"])
		} else {
			fmt.Fprintln(out, "No changes needed.")
		}
	case "app api-key create", "app webhook-secret create", "app api-key revoke", "app webhook-secret revoke":
		line("App", value["app_id"])
		line("Credential ID", value["id"])
		line("Name", value["name"])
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
			fmt.Fprintln(table, "ID\tNAME\tCREATED\tEXPIRES\tREVOKED")
			for _, item := range items {
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", item["id"], item["name"], item["created_at"], str(item["expires_at"]), str(item["revoked_at"]))
			}
		} else {
			fmt.Fprintln(table, "ID\tNAME\tCREATED")
			for _, item := range items {
				fmt.Fprintf(table, "%s\t%s\t%s\n", item["id"], item["name"], item["created_at"])
			}
		}
		table.Flush()
	case "plan":
		context(obj(value["target"]))
		fmt.Fprint(out, semantic(obj(value["plan"])))
		if len(list(obj(value["plan"])["changes"])) > 0 {
			fmt.Fprintln(out, "Next: aimount apply to review and confirm.")
		}
	case "apply":
		context(obj(value["target"]))
		if value["changed"] == true {
			fmt.Fprintln(out, "Stack applied.")
		} else {
			fmt.Fprintln(out, "Stack is up to date. No changes applied.")
		}
		for _, resource := range objects(value["resources"]) {
			fmt.Fprintf(out, "  %s %s %s\n", textValue(str(resource["operation"])), textValue(str(resource["kind"])), textValue(str(resource["id"])))
		}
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
