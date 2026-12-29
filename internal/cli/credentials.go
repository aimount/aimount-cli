package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

const appCredentialsScope = "app_credentials"
const quotaWriteScope = "quotas:write"

func hasAppCredentials(identity object) bool {
	return obj(identity["authentication"])[appCredentialsScope] == true
}

func credentialIDValid(id string) bool {
	return len(id) == 16 && strings.Trim(id, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") == ""
}

func credentialCollection(path string) string {
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(path, "/")
	if len(parts) >= 8 && strings.HasPrefix(path, managementBase+"apps/") && parts[5] == "environments" {
		if (len(parts) == 8 || len(parts) == 9) && parts[7] == "keys" {
			return "keys"
		}
		if (len(parts) == 10 || len(parts) == 11) && parts[7] == "integration" && parts[9] == "secrets" {
			return "secrets"
		}
	}
	if (len(parts) == 7 || len(parts) == 8) && parts[1] == "v0" && parts[2] == "projects" && parts[4] == "apps" {
		if parts[6] == "runtime-credentials" || parts[6] == "tool-secrets" {
			return parts[6]
		}
	}
	return ""
}

// Only recognized pre-commit errors are safe to report as definite refusals.
func safeCredentialError(status int, code string) string {
	switch status {
	case 400:
		if code == "validation_failed" || code == "name_reserved" {
			return code
		}
	case 401:
		if code == "invalid_credential" || code == "unauthorized" {
			return code
		}
	case 403:
		if code == "permission_denied" || code == "app_credentials_required" {
			return code
		}
	case 404:
		if code == "not_found" {
			return code
		}
	case 409:
		if code == "app_archived" || code == "tool_secret_limit" || code == "webhook_secret_limit" || code == "credential_name_conflict" {
			return code
		}
	case 413:
		if code == "payload_too_large" {
			return code
		}
	}
	return "request_failed"
}

func credentialMetadata(m object, app string, runtime bool) object {
	if !credentialIDValid(str(m["id"])) || !validCredentialName(str(m["name"])) {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, str(m["created_at"])); err != nil {
		return nil
	}
	out := fields(m, "id", "name", "created_at")
	if runtime {
		if m["app_id"] != app {
			return nil
		}
		if raw, present := m["scopes"]; present {
			scopes, ok := raw.([]any)
			if !ok || len(scopes) > 1 || len(scopes) == 1 && scopes[0] != quotaWriteScope {
				return nil
			}
			out["scopes"] = scopes
		}
		for _, field := range []string{"expires_at", "revoked_at"} {
			if value, present := m[field]; present {
				if _, err := time.Parse(time.RFC3339Nano, str(value)); err != nil {
					return nil
				}
				out[field] = value
			}
		}
	}
	out["app_id"] = app
	return out
}

func listAppCredentials(ctx context.Context, c *Client, path, app string, runtime bool) ([]object, error) {
	var items []any
	var err error
	if runtime {
		items, err = c.pages(ctx, path)
	} else {
		// Webhook inventory is unpaginated and includes only unrevoked secrets.
		var page object
		page, err = c.request(ctx, "GET", path, "", "")
		items, _ = page["items"].([]any)
	}
	if err != nil {
		return nil, err
	}
	invalid := &APIError{Status: 200, Code: "invalid_response"}
	if items == nil || !runtime && len(items) > 2 {
		return nil, invalid
	}
	safe := make([]object, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		raw := obj(item)
		if runtime && strings.HasPrefix(path, managementBase) {
			meta := fields(raw, "id", "name", "created_at")
			meta["app_id"] = app
			if raw["expires_at"] != nil {
				meta["expires_at"] = raw["expires_at"]
			}
			if obj(raw["permissions"])["quotas"] == "write" {
				meta["scopes"] = []any{quotaWriteScope}
			}
			raw = meta
		}
		m := credentialMetadata(raw, app, runtime)
		id := str(m["id"])
		if m == nil || seen[id] {
			return nil, invalid
		}
		safe = append(safe, m)
		seen[id] = true
	}
	return safe, nil
}

func credentialPath(project, app string, api bool) string {
	if idValid(project, "env") {
		base := managementBase + "apps/" + app + "/environments/" + project
		if api {
			return base + "/keys"
		}
		return base + "/integration/tools/secrets"
	}
	base := "/v0/projects/" + project + "/apps/" + app
	if api {
		return base + "/runtime-credentials"
	}
	return base + "/tool-secrets"
}

func (r *runner) manageAppCredentials(c *Client, o Options, project, app string) (object, error) {
	if o.Command == connect {
		return r.connectApp(c, o, project, app)
	}
	api := o.Command == apiKeys
	label := "webhook signing secret"
	if api {
		label = "App API key"
	}
	if o.Args[0] == "create" {
		name, err := r.credentialName(o, o.CredentialName, label)
		if err != nil {
			return nil, err
		}
		d, err := r.destination(o, false)
		if err != nil {
			return nil, err
		}
		defer d.close()
		var meta object
		var value string
		if o.environmentCredentials() {
			var id string
			id, value, err = r.issueEnvironment(c, credentialPath(project, app, api), project, name, api, o.QuotasWrite)
			meta = object{"id": id, "app_id": app, "name": name, "environment_id": project}
			if o.QuotasWrite {
				meta["scopes"] = []any{quotaWriteScope}
			}
		} else {
			meta, value, err = r.issue(c, o, project, app, name, api)
		}
		if err != nil {
			return nil, err
		}
		delivery := r.deliver(o, d, value, value)
		if delivery == "" {
			return nil, deliveryError(meta)
		}
		meta["delivery"] = delivery
		return meta, nil
	}
	path := credentialPath(project, app, api)
	items, err := listAppCredentials(r.ctx, c, path, app, api)
	if err != nil {
		return nil, err
	}
	if o.Args[0] == "list" {
		return object{"app_id": app, "items": items}, nil
	}
	var selected object
	var choices []any
	for _, item := range items {
		if item["revoked_at"] != nil {
			continue
		}
		if len(o.Args) == 2 && item["id"] == o.Args[1] {
			selected = item
		}
		choices = append(choices, item)
	}
	if len(o.Args) == 1 {
		selected, err = r.selectItem(choices, "Select the "+label+" to revoke", o, false)
		if err != nil {
			return nil, err
		}
	}
	if selected == nil {
		return nil, commandError("credential_not_found", "No matching unrevoked credential; check the selected App and list its IDs", 1)
	}
	id := str(selected["id"])
	if err := r.confirm("Revoke "+label+" "+wire(selected["name"])+" ("+id+") for App "+app+"? Use --yes to approve.", o, o.Yes); err != nil {
		return nil, err
	}
	if _, err = c.request(r.ctx, "DELETE", path+"/"+id, "", ""); err != nil {
		if refusal(err) != nil {
			return nil, err
		}
		if o.environmentCredentials() {
			return nil, commandError("credential_revoke_unknown", "Revocation unconfirmed. Check ID "+id+" in Environment "+project, 1)
		}
		return nil, commandError("credential_revoke_unknown", "Revocation unconfirmed. Check ID "+id+" with: "+o.suggest(o.Command+" list id:"+app, project), 1)
	}
	return object{"id": id, "app_id": app, "name": selected["name"], "revoked": true}, nil
}

func (r *runner) credentialName(o Options, name, label string) (string, error) {
	if name == "" {
		if o.NonInteractive {
			return "", commandError("command_invalid", "Provide --name for the new App API key", 1)
		}
		var err error
		name, err = r.ask("Name for the "+label+" (empty cancels):", o)
		if err != nil {
			return "", err
		}
		if name == "" {
			return "", commandError("cancelled", "Cancelled", 3)
		}
	}
	if !validCredentialName(name) {
		return "", invalidCredentialName()
	}
	return name, nil
}

func refusal(err error) *APIError {
	var api *APIError
	if errors.As(err, &api) && safeCredentialError(api.Status, api.Code) != "request_failed" {
		return api
	}
	return nil
}

func (r *runner) issue(c *Client, o Options, project, app, name string, api bool) (object, string, error) {
	path := credentialPath(project, app, api)
	label, group := "webhook signing secret", webhookSecrets
	if api {
		label, group = "App API key", apiKeys
	}
	unknown := commandError("credential_create_unknown", "Issuance unconfirmed. The one-time value cannot be recovered. Check IDs before another attempt: "+o.suggest(group+" list id:"+app, project), 1)
	for {
		if r.ctx.Err() != nil {
			return nil, "", commandError("cancelled", "Cancelled before issuing "+label, 3)
		}
		body := object{"name": name}
		if api && o.QuotasWrite {
			body["scopes"] = []string{quotaWriteScope}
		}
		response, err := c.request(r.ctx, "POST", path, wire(body), "")
		if err != nil {
			problem := refusal(err)
			if problem == nil {
				return nil, "", unknown
			}
			if problem.Code != "credential_name_conflict" || o.NonInteractive {
				return nil, "", err
			}
			fmt.Fprintln(r.errOut, problem.Error())
			name, err = r.credentialName(o, "", label)
			if err != nil {
				return nil, "", err
			}
			continue
		}
		meta, value, prefix := response, str(response["secret"]), "whsec_"
		if api {
			meta, value, prefix = obj(response["credential"]), str(response["token"]), "aim_runtime_"
		}
		safe := credentialMetadata(meta, app, api)
		if safe == nil || safe["name"] != name || safe["revoked_at"] != nil || api && (len(list(safe["scopes"])) != 0) != o.QuotasWrite {
			return nil, "", unknown
		}
		b64, ok := strings.CutPrefix(value, prefix)
		if !ok {
			return nil, "", deliveryError(safe)
		}
		if api {
			id, rest, found := strings.Cut(b64, "_")
			if !found || !credentialIDValid(id) {
				return nil, "", deliveryError(safe)
			}
			if id != safe["id"] {
				return nil, "", unknown
			}
			b64 = rest
		}
		if len(b64) != 43 {
			return nil, "", deliveryError(safe)
		}
		if decoded, err := base64.RawURLEncoding.Strict().DecodeString(b64); err != nil || len(decoded) != 32 {
			return nil, "", deliveryError(safe)
		}
		return safe, value, nil
	}
}

func deliveryError(safe object) error {
	return &CommandError{Code: "credential_file_unconfirmed", Message: "Credential " + str(safe["id"]) + " was issued for App " + str(safe["app_id"]) + ", but delivery is unconfirmed; inspect the destination and reconcile IDs before replacing it", Exit: 1, Details: fields(safe, "id", "app_id")}
}
