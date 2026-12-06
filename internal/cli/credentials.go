package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const applicationCredentialsScope = "application_credentials"

func hasApplicationCredentials(identity object) bool {
	return obj(identity["authentication"])[applicationCredentialsScope] == true
}

func credentialIDValid(id string) bool {
	return len(id) == 16 && strings.Trim(id, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") == ""
}

func credentialCollection(path string) string {
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(path, "/")
	if (len(parts) == 7 || len(parts) == 8) && parts[1] == "v0" && parts[2] == "projects" && parts[4] == "applications" {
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
		if code == "permission_denied" || code == "application_credentials_required" {
			return code
		}
	case 404:
		if code == "not_found" {
			return code
		}
	case 409:
		if code == "application_archived" || code == "tool_secret_limit" || code == "credential_name_conflict" {
			return code
		}
	case 413:
		if code == "payload_too_large" {
			return code
		}
	}
	return "request_failed"
}

func credentialMetadata(m object, application string, runtime bool) object {
	if !credentialIDValid(str(m["id"])) || !nameRE.MatchString(str(m["name"])) {
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, str(m["created_at"])); err != nil {
		return nil
	}
	out := fields(m, "id", "name", "created_at")
	if runtime {
		if m["application_id"] != application {
			return nil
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
	out["application_id"] = application
	return out
}

func listApplicationCredentials(ctx context.Context, c *Client, path, application string, runtime bool) ([]object, error) {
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
		m := credentialMetadata(obj(item), application, runtime)
		id := str(m["id"])
		if m == nil || seen[id] {
			return nil, invalid
		}
		safe = append(safe, m)
		seen[id] = true
	}
	return safe, nil
}

func manageApplicationCredentials(ctx context.Context, c *Client, o Options, project, application string) (object, error) {
	runtime := o.Command == "runtime-keys"
	path := "/v0/projects/" + project + "/applications/" + application + "/tool-secrets"
	if runtime {
		path = "/v0/projects/" + project + "/applications/" + application + "/runtime-credentials"
	}
	switch o.Args[0] {
	case "list":
		items, err := listApplicationCredentials(ctx, c, path, application, runtime)
		if err != nil {
			return nil, err
		}
		return object{"application_id": application, "items": items}, nil
	case "revoke":
		var id string
		if o.CredentialName == "" {
			id = o.Args[1]
		} else {
			items, err := listApplicationCredentials(ctx, c, path, application, runtime)
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				if item["name"] != o.CredentialName || item["revoked_at"] != nil {
					continue
				}
				if id != "" {
					return nil, commandError("credential_name_ambiguous", "More than one unrevoked credential has that name; no credential was revoked", 1)
				}
				id = str(item["id"])
			}
			if id == "" {
				return nil, commandError("credential_not_found", "No unrevoked credential has that name in the selected Application", 1)
			}
		}
		if _, err := c.request(ctx, "DELETE", path+"/"+id, "", ""); err != nil {
			return nil, err
		}
		return object{"id": id, "application_id": application, "revoked": true}, nil
	default: // create
		return createApplicationCredential(ctx, c, o, path, application, runtime)
	}
}

func createApplicationCredential(ctx context.Context, c *Client, o Options, path, application string, runtime bool) (object, error) {
	unavailable := commandError("credential_file_unavailable", "Cannot prepare --secret-file in a safe writable directory; credential creation was not sent", 1)
	if strings.HasSuffix(o.SecretFile, string(filepath.Separator)) || strings.HasSuffix(o.SecretFile, "/.") || strings.HasSuffix(o.SecretFile, "/..") {
		return nil, unavailable
	}
	absolute, err := filepath.Abs(o.SecretFile)
	if err != nil || absolute == string(filepath.Separator) {
		return nil, unavailable
	}
	dir, final := filepath.Dir(absolute), filepath.Base(absolute)
	dirInfo, err := os.Lstat(dir)
	if err != nil || !credentialDirectorySafe(dirInfo) {
		return nil, unavailable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, unavailable
	}
	defer root.Close()
	pinnedDir, err := root.Stat(".")
	if err != nil || !os.SameFile(dirInfo, pinnedDir) || !credentialDirectorySafe(pinnedDir) {
		return nil, unavailable
	}
	if _, err := root.Lstat(final); err == nil {
		return nil, commandError("credential_file_exists", "The --secret-file destination already exists; credential creation was not sent", 1)
	} else if !os.IsNotExist(err) {
		return nil, unavailable
	}
	stage := ".aimount-credential-" + rand.Text()
	staged, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, unavailable
	}
	defer staged.Close()
	stageInfo, err := staged.Stat()
	if err != nil {
		return nil, unavailable
	}
	sameStage := func(name string) bool {
		info, err := root.Lstat(name)
		return err == nil && os.SameFile(info, stageInfo)
	}
	defer func() {
		if sameStage(stage) {
			_ = root.Remove(stage)
		}
	}()
	// Verify no-clobber publication support before sending a POST.
	probe := stage + ".probe"
	if staged.Chmod(0600) != nil || root.Link(stage, probe) != nil || root.Remove(probe) != nil || syncPullDir(root, ".") != nil {
		return nil, unavailable
	}
	if ctx.Err() != nil {
		return nil, commandError("cancelled", "Cancelled; credential creation was not sent", 3)
	}
	unknown := commandError("credential_create_unknown", "Credential issuance could not be confirmed; inspect credential metadata or retry with the same name in the same Application", 1)
	response, err := c.request(ctx, "POST", path, wire(object{"name": o.CredentialName}), "")
	if err != nil {
		var refusal *APIError
		if errors.As(err, &refusal) && safeCredentialError(refusal.Status, refusal.Code) != "request_failed" {
			return nil, err
		}
		return nil, unknown
	}
	m, value := response, str(response["secret"])
	if runtime {
		m, value = obj(response["credential"]), str(response["token"])
	}
	safe := credentialMetadata(m, application, runtime)
	if safe == nil || safe["name"] != o.CredentialName || safe["revoked_at"] != nil {
		return nil, unknown
	}
	unconfirmed := &CommandError{
		Code:    "credential_file_unconfirmed",
		Message: "Credential " + str(safe["id"]) + " was issued for Application " + application + ", but local file publication did not complete; inspect the destination and reconcile before creating a replacement",
		Exit:    1,
		Details: fields(safe, "id", "application_id"),
	}
	prefix := "whsec_"
	if runtime {
		prefix = "aim_runtime_"
	}
	b64, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return nil, unconfirmed
	}
	var tokenID string
	if runtime {
		tokenID, b64, ok = strings.Cut(b64, "_")
		if !ok || !credentialIDValid(tokenID) {
			return nil, unconfirmed
		}
	}
	if len(b64) != 43 {
		return nil, unconfirmed
	}
	if decoded, err := base64.RawURLEncoding.Strict().DecodeString(b64); err != nil || len(decoded) != 32 {
		return nil, unconfirmed
	}
	if runtime && tokenID != str(safe["id"]) {
		return nil, unknown
	}
	currentStage, err := root.Lstat(stage)
	if err != nil || !os.SameFile(currentStage, stageInfo) || currentStage.Mode() != 0600 {
		return nil, unconfirmed
	}
	if n, err := staged.WriteString(value); err != nil || n != len(value) || staged.Sync() != nil || staged.Close() != nil {
		return nil, unconfirmed
	}
	currentDir, err := os.Lstat(dir)
	if err != nil || !credentialDirectorySafe(currentDir) || !os.SameFile(currentDir, pinnedDir) {
		return nil, unconfirmed
	}
	if root.Link(stage, final) != nil {
		return nil, unconfirmed
	}
	published, err := root.Lstat(final)
	if err != nil || !os.SameFile(published, stageInfo) || published.Mode() != 0600 || !sameStage(stage) || root.Remove(stage) != nil || syncPullDir(root, ".") != nil {
		return nil, unconfirmed
	}
	return safe, nil
}

func credentialDirectorySafe(info os.FileInfo) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode().Perm()&0022 == 0 && int(sys.Uid) == os.Geteuid()
}
