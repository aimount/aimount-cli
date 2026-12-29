package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"time"
)

func automationPolicy(path string) (object, error) {
	if path == "" {
		return object{"resources": object{"agents": "full", "models": "full", "tools": "full", "storages": "write", "access": "full"}}, nil
	}
	invalid := commandError("invalid_policy", "Provide a JSON object with resources and optional document_storage_ids", 1)
	f, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return nil, invalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(raw) > 8192 {
		return nil, invalid
	}
	v, err := decodeJSON(raw, true)
	m := obj(v)
	if err != nil || obj(m["resources"]) == nil {
		return nil, invalid
	}
	for k := range m {
		if k != "resources" && k != "document_storage_ids" {
			return nil, invalid
		}
	}
	return m, nil
}

func tokenMetadata(raw object, env string) object {
	if !idValid(str(raw["id"]), "aut") || raw["environment_id"] != env || !validCredentialName(str(raw["display_name"])) || obj(raw["resources"]) == nil {
		return nil
	}
	if _, ok := exactInt(raw["version"], math.MaxInt64, 1); !ok {
		return nil
	}
	switch raw["status"] {
	case "active", "expired", "revoked":
	default:
		return nil
	}
	m := fields(raw, "id", "environment_id", "display_name", "status", "version", "creator_id", "created_via", "created_at", "expires_at", "revoked_at", "previous_secret_until")
	grants := managementPermissions(object{"resources": raw["resources"]})
	if grants == nil {
		return nil
	}
	m["resources"] = grants["resources"]
	if ids, ok := raw["document_storage_ids"]; ok {
		list, ok := ids.([]any)
		if !ok || len(list) == 0 {
			return nil
		}
		for _, id := range list {
			if !idValid(str(id), "sto") {
				return nil
			}
		}
		m["document_storage_ids"] = list
	}
	return m
}

func (r *runner) automationToken(c *Client, o Options, target object) (object, error) {
	app, env := str(obj(target["app"])["id"]), str(obj(target["environment"])["id"])
	base := managementBase + "apps/" + app + "/environments/" + env + "/automation-tokens"
	action := o.Args[0]
	path, method, key := base, "POST", uuid()
	var current object
	invalid := commandError("invalid_response", "Invalid Automation Token inventory", 1)
	if action != "create" {
		page, err := c.request(r.ctx, "GET", base, "", "")
		if err != nil {
			return nil, err
		}
		items, ok := page["items"].([]any)
		if !ok {
			return nil, invalid
		}
		seen := map[string]bool{}
		for i, v := range items {
			m := tokenMetadata(obj(v), env)
			if m == nil || seen[str(m["id"])] {
				return nil, invalid
			}
			seen[str(m["id"])] = true
			items[i] = m
			if action != "list" && m["id"] == o.Args[1] {
				current = m
			}
		}
		if action == "list" {
			return object{"items": items}, nil
		}
		if current == nil || current["status"] != "active" {
			return nil, commandError("token_unavailable", "Select an active Automation Token in this Environment", 1)
		}
		path += "/" + o.Args[1]
	}
	body := object{}
	switch action {
	case "create", "edit":
		if action == "edit" && o.TokenPolicy == "" {
			return nil, commandError("policy_required", "Provide the complete replacement --policy", 1)
		}
		policy, err := automationPolicy(o.TokenPolicy)
		if err != nil {
			return nil, err
		}
		body = policy
		if action == "edit" {
			method = "PUT"
			body["expected_version"] = current["version"]
			if o.CredentialName == "" {
				o.CredentialName = str(current["display_name"])
			}
			fmt.Fprintln(r.errOut, "All active secrets will receive the replacement permissions.")
		}
		if !validCredentialName(o.CredentialName) {
			return nil, invalidCredentialName()
		}
		body["display_name"] = o.CredentialName
	case "rotate":
		hours, ok := map[string]int{"": 0, "none": 0, "1h": 1, "24h": 24, "7d": 168}[o.Overlap]
		if !ok {
			return nil, commandError("invalid_overlap", "Choose none, 1h, 24h or 7d", 1)
		}
		if current["previous_secret_until"] != nil {
			fmt.Fprintln(r.errOut, "Rotating again immediately invalidates the oldest secret.")
		}
		path += "/rotate"
		body = object{"overlap_hours": hours, "expected_version": current["version"]}
	case "revoke":
		method, key = "DELETE", ""
		path += "?expected_version=" + fmt.Sprint(current["version"])
	}
	if o.TokenExpiry == "never" {
		if action != "create" {
			body["indefinite"] = true
		}
	} else if o.TokenExpiry != "" {
		if _, err := time.Parse(time.RFC3339, o.TokenExpiry); err != nil {
			return nil, commandError("invalid_expiry", "Provide an RFC 3339 expiry or never", 1)
		}
		body["expires_at"] = o.TokenExpiry
	}
	raw := ""
	if method != "DELETE" {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		raw = string(data)
	}
	if err := r.confirm(action+" Automation Token in "+env+" "+str(current["id"])+"? "+textValue(raw), o, o.Yes); err != nil {
		return nil, err
	}
	var dst *destination
	if action == "create" || action == "rotate" {
		var err error
		dst, err = r.destination(o, false)
		if err != nil {
			return nil, err
		}
		defer dst.close()
	}
	unknown := commandError("automation_outcome_unknown", "Check automation-token list in "+env+" before another change. No automatic retry was made.", 1)
	result, err := c.request(r.ctx, method, path, raw, key)
	if err != nil {
		var problem *APIError
		if errors.As(err, &problem) && problem.Unknown {
			return nil, unknown
		}
		return nil, err
	}
	if action == "revoke" {
		return object{"id": current["id"], "status": "revoked"}, nil
	}
	meta := result
	if dst != nil {
		meta = obj(result["token"])
	}
	m := tokenMetadata(meta, env)
	if m == nil || m["status"] != "active" || current != nil && m["id"] != current["id"] {
		return nil, unknown
	}
	if dst != nil {
		secret := str(result["access_token"])
		if !strings.HasPrefix(secret, "aim_"+str(m["id"])+"_") || !regexp.MustCompile(`^aim_aut_[0-9A-HJKMNP-TV-Z]{16}_[A-Za-z0-9_-]{43}$`).MatchString(secret) {
			return nil, unknown
		}
		if !dst.publish(r.ctx, secret) {
			return nil, commandError("automation_delivery_failed", "Secret not delivered. Review and revoke or rotate "+str(m["id"]), 1)
		}
		m["delivered"] = true
	}
	return m, nil
}
