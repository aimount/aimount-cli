package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const appCredentialsScope = "app_credentials"
const quotaWriteScope = "quotas:write"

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
		if runtime {
			meta := fields(raw, "id", "name", "created_at", "revoked_at")
			if raw["app_id"] != nil && raw["app_id"] != app {
				return nil, invalid
			}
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

func (o Options) signingChannel() (string, string) {
	if o.Channel == "events" {
		return "Event", eventSecret
	}
	return "Tool", toolSecret
}

func credentialPath(env, app, key string) string {
	base := managementBase + "apps/" + app + "/environments/" + env
	return base + map[string]string{assistantKey: "/keys", toolSecret: "/integration/tools/secrets", eventSecret: "/integration/events/secrets"}[key]
}

func (r *runner) manageAppCredentials(c *Client, o Options, env, app string) (object, error) {
	if o.Command == connect {
		return r.connectApp(c, o, env, app)
	}
	api := o.Command == apiKeys
	channel, key := o.signingChannel()
	label := channel + " signing secret"
	if api {
		label, key = "App API key", assistantKey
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
		var id, value string
		for {
			id, value, err = r.issueEnvironment(c, app, env, name, key, o.QuotasWrite)
			p := refusal(err)
			if o.NonInteractive || p == nil || p.Code != "credential_name_conflict" {
				break
			}
			fmt.Fprintln(r.errOut, p.Error())
			name, err = r.credentialName(o, "", label)
			if err != nil {
				return nil, err
			}
		}
		if err != nil {
			return nil, err
		}
		meta := object{"id": id, "app_id": app, "name": name, "environment_id": env}
		if o.QuotasWrite {
			meta["scopes"] = []any{quotaWriteScope}
		}
		delivery := r.deliver(o, d, value, value)
		if delivery == "" {
			return nil, deliveryError(meta)
		}
		meta["delivery"] = delivery
		return meta, nil
	}
	path := credentialPath(env, app, key)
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
		return nil, commandError("credential_revoke_unknown", "Revocation unconfirmed. Check ID "+id+" in Environment "+env, 1)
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

func deliveryError(safe object) error {
	return &CommandError{Code: "credential_file_unconfirmed", Message: "Credential " + str(safe["id"]) + " was issued for App " + str(safe["app_id"]) + ", but delivery is unconfirmed; inspect the destination and reconcile IDs before replacing it", Exit: 1, Details: fields(safe, "id", "app_id")}
}
