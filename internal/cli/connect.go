package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	appIDVar   = "AIMOUNT_APP_ID"
	apiKeyVar  = "AIMOUNT_API_KEY"
	webhookVar = "AIMOUNT_WEBHOOK_SECRET"
)

// A deliberately narrow dotenv subset. Keep all source bytes outside empty values.
var assignment = regexp.MustCompile(`^([ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z_0-9]*)[ \t]*=[ \t]*)(?:"([^"\\]*)"|'([^'\\]*)'|([^\s"'#\x60\\]*))([ \t]*(?:#.*)?)$`)

type dotenvFile struct {
	lines   []string
	values  map[string]string
	empty   map[string]int
	newline string
}

func parseDotenv(data, app string) (dotenvFile, error) {
	d := dotenvFile{newline: "\n", values: map[string]string{}, empty: map[string]int{}}
	invalid := commandError("dotenv_invalid", "Resolve duplicate names or ambiguous dotenv syntax before connecting; use simple single-line assignments", 1)
	if !utf8.ValidString(data) || strings.ContainsRune(data, 0) {
		return d, invalid
	}
	if strings.Contains(data, "\r\n") {
		d.newline = "\r\n"
	}
	if data != "" {
		d.lines = strings.SplitAfter(data, "\n")
	}
	for i, raw := range d.lines {
		line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		if strings.ContainsRune(line, '\r') || strings.HasSuffix(raw, "\r") {
			return d, invalid
		}
		if s := strings.TrimLeft(line, " \t"); s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		m := assignment.FindStringSubmatch(line)
		if m == nil {
			return d, invalid
		}
		key, value := m[2], m[3]+m[4]+m[5]
		if _, ok := d.values[key]; ok {
			return d, invalid
		}
		d.values[key] = value
		if key != appIDVar && key != apiKeyVar && key != webhookVar && key != assistantKey && key != assistantEnv && key != toolSecret && key != eventSecret && key != "AIMOUNT_API_URL" {
			// A framework may expand an unrelated variable into public client configuration.
			if strings.Contains(value, "$AIMOUNT_") || strings.Contains(value, "${AIMOUNT_") {
				return d, invalid
			}
			continue
		}
		if strings.Contains(value, "$") || strings.TrimSpace(value) != value {
			return d, invalid
		}
		if value == "" {
			d.empty[key] = i
		}
	}
	if id := d.values[appIDVar]; id != "" && id != app || id == "" && (d.values[apiKeyVar] != "" || d.values[webhookVar] != "") {
		return d, commandError("dotenv_app_mismatch", "Verify AIMOUNT_APP_ID and the configured credentials; choose a file for the selected App", 1)
	}
	return d, nil
}

func (d dotenvFile) merge(settings map[string]string) string {
	var extra strings.Builder
	for _, key := range []string{appIDVar, apiKeyVar, webhookVar, "AIMOUNT_API_URL", assistantEnv, assistantKey, toolSecret, eventSecret} {
		value := settings[key]
		if value == "" || d.values[key] != "" {
			continue
		}
		if i, ok := d.empty[key]; ok {
			raw := d.lines[i]
			line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
			m := assignment.FindStringSubmatch(line)
			comment := m[6]
			if strings.HasPrefix(comment, "#") {
				comment = " " + comment
			}
			d.lines[i] = m[1] + value + comment + raw[len(line):]
		} else {
			extra.WriteString(key + "=" + value + d.newline)
		}
	}
	before := strings.Join(d.lines, "")
	if before != "" && !strings.HasSuffix(before, "\n") && extra.Len() > 0 {
		before += d.newline
	}
	return before + extra.String()
}

func (r *runner) connectApp(c *Client, o Options, project, app string) (object, error) {
	d, err := r.destination(o, true)
	if err != nil {
		return nil, err
	}
	defer d.close()
	file, err := parseDotenv(d.before, app)
	if err != nil {
		return nil, err
	}
	if d.copyCommand != nil {
		if err := r.confirmClipboardKey(c, o, project, app); err != nil {
			return nil, err
		}
	} else if o.Output != "json" {
		fmt.Fprintln(r.errOut, "File:", displayPath(filepath.Join(d.dir, d.final)))
		for _, field := range []struct{ key, label, present string }{
			{appIDVar, "App ID", "matches"}, {apiKeyVar, "API key", "already set"}, {webhookVar, "Webhook signing secret", "already set"},
		} {
			state := "not configured"
			if file.values[field.key] != "" {
				state = field.present
			}
			fmt.Fprintf(r.errOut, "%s: %s\n", field.label, state)
		}
	}
	settings := map[string]string{}
	var names []string
	if file.values[appIDVar] == "" {
		names = append(names, appIDVar)
	}
	needKey := file.values[apiKeyVar] == ""
	if needKey {
		o.CredentialName, err = r.credentialName(o, o.CredentialName, "App API key")
		if err != nil {
			return nil, err
		}
		names = append(names, apiKeyVar)
	}
	needWebhook := file.values[webhookVar] == "" && o.WebhookName != ""
	if file.values[webhookVar] == "" && !needWebhook && !o.NonInteractive {
		answer, err := r.ask("Also configure webhook signing? [y/N]", o)
		if err != nil {
			return nil, err
		}
		needWebhook = strings.EqualFold(answer, "y")
	}
	if needWebhook {
		o.WebhookName, err = r.credentialName(o, o.WebhookName, "webhook signing secret")
		if err != nil {
			return nil, err
		}
		names = append(names, webhookVar)
	}
	result := object{"app_id": app, "changed": false}
	if len(names) == 0 {
		return result, nil
	}
	plan := "App " + app + ": add or fill " + strings.Join(names, ", ")
	if needKey && o.QuotasWrite {
		plan += " (new key includes quotas:write)"
	}
	if o.Output != "json" && o.Yes {
		fmt.Fprintln(r.errOut, plan)
	}
	if err := r.confirm(plan+"? Use --yes to approve.", o, o.Yes); err != nil {
		return nil, err
	}
	settings[appIDVar] = app
	if needKey {
		meta, value, err := r.issue(c, o, project, app, o.CredentialName, true)
		if err != nil {
			return nil, err
		}
		settings[apiKeyVar] = value
		result["api_key_id"] = meta["id"]
		if scopes, ok := meta["scopes"]; ok {
			result["api_key_scopes"] = scopes
		}
	}
	var webhookErr error
	if needWebhook {
		meta, value, issueErr := r.issue(c, o, project, app, o.WebhookName, false)
		if issueErr != nil {
			if !needKey {
				return nil, issueErr
			}
			webhookErr = issueErr
		} else {
			settings[webhookVar] = value
			result["webhook_secret_id"] = meta["id"]
		}
	}
	block := dotenvFile{newline: "\n"}.merge(settings)
	delivery := r.deliver(o, d, file.merge(settings), block)
	result["changed"] = delivery != ""
	result["delivery"] = delivery
	if delivery == "" || webhookErr != nil {
		return nil, connectionFailure(result, webhookErr)
	}
	return result, nil
}

func connectionFailure(result object, webhookErr error) error {
	ce := &CommandError{Code: "credential_file_unconfirmed", Exit: 1, Details: result}
	ids := "App " + str(result["app_id"])
	if id := str(result["api_key_id"]); id != "" {
		ids += ", API key " + id
	}
	if id := str(result["webhook_secret_id"]); id != "" {
		ids += ", webhook secret " + id
	}
	if result["delivery"] == "" {
		ce.Message = ids + ": issued but delivery unconfirmed; inspect the destination and reconcile IDs before replacing credentials."
	} else {
		ce.Message = ids + ": settings delivered to " + str(result["delivery"]) + "."
	}
	if webhookErr != nil {
		ce.Message += " Webhook setup incomplete: " + webhookErr.Error()
		var api *APIError
		var cmd *CommandError
		if errors.As(webhookErr, &api) {
			ce.Code = api.Code
			result["status"] = api.Status
			if api.Status == 409 {
				ce.Exit = 2
			}
			if api.CredentialID != "" {
				result["credential_id"] = api.CredentialID
			}
		} else if errors.As(webhookErr, &cmd) {
			ce.Code, ce.Exit = cmd.Code, cmd.Exit
			if id := cmd.Details["id"]; id != nil {
				result["webhook_secret_id"] = id
			}
		}
		result["webhook_error"] = ce.Code
		if result["delivery"] == "" {
			ce.Code = "credential_file_unconfirmed"
			ce.Exit = 1
		}
	}
	return ce
}

func (r *runner) confirmClipboardKey(c *Client, o Options, project, app string) error {
	items, err := listAppCredentials(r.ctx, c, credentialPath(project, app, true), app, true)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		fmt.Fprintln(r.errOut, "Existing App API keys (their one-time values cannot be recovered):")
		for _, item := range items {
			fmt.Fprintln(r.errOut, wire(item["name"]), item["id"])
		}
		if err := r.confirm("Issue a new App API key for "+app+"?", o, false); err != nil {
			return err
		}
	}
	return nil
}
