package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Result struct {
	Command  string
	Value    any
	Warnings []string
	Next     string
	API      string
}
type runner struct {
	ctx    context.Context
	in     io.Reader
	errOut io.Writer
	env    map[string]string
	input  *bufio.Reader
}

func (r *runner) ask(message string, o Options) (string, error) {
	s, err := r.readLine(message, o)
	if err == io.EOF {
		return s, nil
	}
	return s, err
}

func (r *runner) readLine(message string, o Options) (string, error) {
	if o.NonInteractive {
		return "", commandError("confirmation_required", message, 3)
	}
	fmt.Fprint(r.errOut, message+" ")
	if r.input == nil {
		r.input = bufio.NewReader(r.in)
	}
	type answer struct {
		s string
		e error
	}
	ready := make(chan answer, 1)
	go func() { s, e := r.input.ReadString('\n'); ready <- answer{s, e} }()
	var s string
	var e error
	select {
	case a := <-ready:
		s, e = a.s, a.e
	case <-r.ctx.Done():
		return "", commandError("cancelled", "Cancelled", 3)
	}
	if e != nil && e != io.EOF {
		return "", commandError("cancelled", "Cancelled", 3)
	}
	if r.ctx.Err() != nil {
		return "", commandError("cancelled", "Cancelled", 3)
	}
	return strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r"), e
}
func (r *runner) confirm(message string, o Options, approved bool) error {
	if approved {
		return nil
	}
	s, e := r.ask(message+" [y/N]", o)
	if e != nil {
		return e
	}
	if strings.ToLower(s) != "y" {
		return commandError("cancelled", "Cancelled", 3)
	}
	return nil
}
func (r *runner) selectItem(items []any, message string, o Options, single bool) (object, error) {
	if len(items) == 0 {
		return nil, nil
	}
	for _, v := range items {
		m := obj(v)
		if m == nil || str(m["id"]) == "" {
			return nil, &APIError{Status: 200, Code: "invalid_response"}
		}
	}
	if single && len(items) == 1 {
		return obj(items[0]), nil
	}
	if o.NonInteractive {
		return nil, commandError("selection_required", message, 3)
	}
	for i, v := range items {
		m := obj(v)
		label := m["name"]
		if m["slug"] != nil {
			fmt.Fprintf(r.errOut, "%d. %s\n", i+1, resourceLabel(m, o.Verbose))
		} else {
			fmt.Fprintf(r.errOut, "%d. %s (%s)\n", i+1, wire(label), wire(m["id"]))
		}
	}
	s, e := r.ask(message+" (empty cancels):", o)
	if e != nil {
		return nil, e
	}
	if s == "" {
		return nil, commandError("cancelled", "Selection cancelled; authentication is retained", 3)
	}
	i, e := strconv.Atoi(s)
	if e != nil || i < 1 || i > len(items) {
		return nil, commandError("selection_invalid", "Invalid selection", 1)
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil, commandError("selection_invalid", "Invalid selection", 1)
		}
	}
	return obj(items[i-1]), nil
}

func (r *runner) run(o Options) (Result, error) {
	result := Result{Command: o.Command, Warnings: []string{}}
	finish := func(command string, v any) (Result, error) {
		result.Command = command
		result.Value = v
		return result, nil
	}
	bad := func(code, message string) (Result, error) { return result, commandError(code, message, 1) }
	offline := o.Command == "render" || o.Command == "generate" && !o.Remote
	localModel := o.Command == "model" && (o.Args[0] == "probe" || o.CustomModel != "")
	if o.Command == "pull" || o.Command == "plan" || o.Command == "apply" || offline || o.Remote || localModel {
		root, lock, err := openResourceRoot(o.Root)
		if err != nil {
			return result, err
		}
		defer lock.Close()
		o.Root = root
		if o.Recover {
			if err := recoverPull(root); err != nil {
				return result, err
			}
			return finish("pull", object{"recovered": true, "files": []string{}})
		}
		if err := noPendingPull(o.Root); err != nil {
			if o.NonInteractive || o.Command == "plan" || offline || o.Remote || localModel {
				return result, err
			}
			if e := r.confirm("Interrupted pull in "+textValue(o.Root)+". Recover local files before continuing?", o, false); e != nil {
				return result, e
			}
			if e := recoverPull(root); e != nil {
				return result, e
			}
		}
	}
	if offline {
		stack, config, err := buildEnvironment(r.ctx, o.Root, o.Layer)
		if err != nil {
			return result, err
		}
		if o.Command == "generate" {
			files, err := generateTypes(r.ctx, o, stack, config)
			if err != nil {
				return result, err
			}
			return finish(o.Command, object{"files": files, "checked": o.Check})
		}
		return finish(o.Command, stack)
	}
	if o.Command == "unlink" {
		root, err := openStackDirectory(o.Root)
		if err != nil {
			return result, err
		}
		if root == nil {
			return finish("unlink", object{"unlinked": false})
		}
		defer root.Close()
		removed, err := updateBinding(r.ctx, root, nil, nil)
		if err != nil {
			return result, err
		}
		return finish("unlink", object{"unlinked": removed})
	}
	directory, e := globalDirectory()
	if e != nil {
		return result, e
	}
	authPath := filepath.Join(directory, "auth.json")
	var bindingRoot *os.File
	var binding object
	appList := o.Command == "app" && len(o.Args) > 0 && o.Args[0] == "list"
	if usesBinding(o) || appList {
		bindingRoot, e = openStackDirectory(o.Root)
		if e != nil {
			return result, e
		}
		if bindingRoot != nil {
			defer bindingRoot.Close()
		}
		binding, e = currentBinding(bindingRoot)
		if e != nil {
			return result, e
		}
	}
	var team object
	if usesBinding(o) && bindingRoot != nil {
		root, err := os.OpenRoot(o.Root)
		if err != nil {
			return result, err
		}
		team, err = stackConfig(root)
		root.Close()
		if err != nil {
			return result, err
		}
		if o.Command == "status" && o.Layer == "" {
			o.Layer = str(team["environment"])
		}
	}
	appTarget := usesBinding(o)
	if appTarget {
		if o.Command == "link" && o.App == "" && !o.AppPicker {
			return bad("app_required", "Provide an App to link as org/app or id:app_…")
		}
		if o.App == "" && !o.AppPicker {
			o.App = str(team["app"])
		}
		if err := checkAppSelectors(o, binding, team); err != nil {
			return result, err
		}
	}
	api, e := o.targetAPI(binding, r.env)
	if e != nil {
		return result, e
	}
	result.API = api
	implicitCustom := api != defaultAPI && o.API == ""
	if implicitCustom {
		o.API = api // Recovery hints for auth and discovery must use this installation too.
		if o.FromEnv != "" {
			return result, explicitAPIRequired()
		}
	}
	_, explicitToken := r.env["AIMOUNT_ACCESS_TOKEN"]
	auth := object{"tokens": object{}}
	logout := o.Command == "auth" && o.Args[0] == "logout"
	if !explicitToken || logout {
		auth, e = readState(authPath, "auth")
		if e != nil {
			return result, e
		}
	}
	savedToken := str(obj(auth["tokens"])[api])
	if logout {
		status := "missing"
		if explicitToken {
			result.Warnings = append(result.Warnings, "AIMOUNT_ACCESS_TOKEN remains selected")
		}
		if savedToken != "" {
			status = "invalid"
			if patPattern.MatchString(savedToken) {
				_, err := newClient(api, savedToken).request(r.ctx, "DELETE", currentTokenPath, "", "")
				var problem *APIError
				switch {
				case err == nil:
					status = "revoked"
				case errors.As(err, &problem) && problem.Status == 401 && problem.Code == "invalid_credential":
					status = "invalid"
				default:
					status = "unconfirmed"
				}
			}
			if e = updateAuthContext(r.ctx, authPath, api, "", true, &savedToken); e != nil {
				return result, e
			}
			if status == "unconfirmed" {
				message := "Local authorization removed. Server revocation was not confirmed. Check Personal access tokens in Aimount Console."
				if explicitToken {
					message += " AIMOUNT_ACCESS_TOKEN remains selected."
				}
				return bad("revocation_unconfirmed", message)
			}
		}
		return finish("auth logout", object{"api": api, "logged_out": true, "revocation": status})
	}
	source := "saved PAT"
	token := savedToken
	if explicitToken {
		source = "AIMOUNT_ACCESS_TOKEN"
		token = r.env["AIMOUNT_ACCESS_TOKEN"]
		if strings.TrimSpace(token) == "" {
			return bad("credential_invalid", "AIMOUNT_ACCESS_TOKEN is empty")
		}
	}
	client := newClient(api, token)
	defer client.http.CloseIdleConnections()
	if o.Command == "operation" {
		if token == "" || strings.HasPrefix(token, "aim_aut_") {
			return bad("authentication_required", "Use the personal token that initiated the operation.")
		}
		v, err := client.observeOperation(r.ctx, o.Args[1], o.Args[0] == "wait")
		if err != nil {
			return result, err
		}
		return finish("operation "+o.Args[0], v)
	}
	if o.Command == "auth" && o.Args[0] == "revoke-current" {
		if !explicitToken {
			return bad("credential_required", "Set AIMOUNT_ACCESS_TOKEN explicitly. Use auth logout for a saved session.")
		}
		if err := r.confirm("Revoke both secrets of the token in AIMOUNT_ACCESS_TOKEN?", o, o.Yes); err != nil {
			return result, err
		}
		if _, err := client.request(r.ctx, "DELETE", currentTokenPath, "", ""); err != nil {
			return result, err
		}
		return finish("auth revoke-current", object{"revoked": true})
	}
	var identity object
	login := o.Command == "auth" && o.Args[0] == "login"
	if token != "" {
		identity, e = client.request(r.ctx, "GET", "/v0/auth/identity", "", "")
		if e != nil {
			a, ok := e.(*APIError)
			if !(login && !explicitToken && ok && a.Status == http.StatusUnauthorized && a.Code == "invalid_credential") {
				return result, e
			}
			token = ""
		}
	}
	// Environment tokens and non-interactive login only verify existing authority.
	scope, granted := cliScope, hasCLIGrants
	if o.AppCreate {
		scope = "app_create"
		granted = func(i object) bool { return obj(i["authentication"])["app_create"] == true }
	}
	needsConsent := !explicitToken && !o.NonInteractive && (o.AppCreate || o.Development) && !granted(identity)
	if login && (token == "" || needsConsent) {
		if o.NonInteractive {
			return bad("interactive_login_required", "Supply AIMOUNT_ACCESS_TOKEN or run in an interactive terminal: "+o.suggest("auth login"))
		}
		previousUser := str(obj(identity["principal"])["user_id"])
		grant, e := deviceLogin(r.ctx, api, r.errOut, scope)
		if e != nil {
			return result, e
		}
		// A local failure cannot undo Device issuance. Preserve the original exit category.
		unsaved := func(err error) (Result, error) { return result, fmt.Errorf("%w. %s", err, revokeHint(grant.patID)) }
		if r.ctx.Err() != nil {
			return unsaved(commandError("cancelled", "Device login cancelled; no local publication", 3))
		}
		client = newClient(api, grant.token)
		defer client.http.CloseIdleConnections()
		identity, e = client.request(r.ctx, "GET", "/v0/auth/identity", "", "")
		if r.ctx.Err() != nil {
			return unsaved(commandError("cancelled", "Device login cancelled; no local publication", 3))
		}
		if e != nil {
			return unsaved(e)
		}
		auth, account := obj(identity["authentication"]), obj(identity["principal"])
		if auth["method"] != "pat" || grant.userID != "" && grant.userID != account["user_id"] || auth["pat_id"] != nil && auth["pat_id"] != grant.patID {
			return unsaved(commandError("invalid_response", "Device identity does not match issuance; saved authorization was not replaced", 1))
		}
		if !granted(identity) {
			return unsaved(commandError("device_consent_required", "Device login did not grant all requested permissions; saved authorization was not replaced", 1))
		}
		if previousUser != "" && previousUser != obj(identity["principal"])["user_id"] {
			return unsaved(commandError("account_changed", "Device consent came from a different account; saved authorization was not replaced", 1))
		}
		if e = updateAuthContext(r.ctx, authPath, api, grant.token, false, &savedToken); e != nil {
			return unsaved(e)
		}
		result.Next = o.linkHint(api, "")
		return finish("auth login", object{"api": api, "identity": identity, "authenticated": true, "credential_source": "saved PAT"})
	}
	principal := obj(identity["principal"])
	automation := explicitToken && principal["type"] == "automation"
	if token == "" || !automation && str(principal["user_id"]) == "" {
		return bad("authentication_required", "Not signed in. Run: "+o.suggest("auth login"))
	}
	if login {
		if o.Development && !granted(identity) {
			return bad("development_required", "Current PAT lacks Development permissions")
		}
		if o.AppCreate && !granted(identity) {
			return bad("app_create_required", "Current PAT lacks app_create")
		}
		result.Next = o.linkHint(api, "")
		return finish("auth login", object{"api": api, "identity": identity, "credential_source": source})
	}
	if automation && (appList || o.Command == "org" || o.Command == "dev" || o.Command == "app" && o.Args[0] == "create" || o.AppPicker) {
		return bad("permission_denied", "Automation Token is limited to one Environment. Select it with --app and --env.")
	}
	if o.Command == "app" && o.Args[0] == "create" {
		target, err := r.createApp(client, identity, o)
		if err != nil {
			return result, err
		}
		target["api"] = api
		return finish("app create", target)
	}
	if appList {
		items, err := client.listApps(r.ctx, o.Organization)
		if err != nil {
			return result, err
		}
		return finish("app list", object{"items": items, "api": api, "saved_app": binding["app_id"], "saved_api": binding["api_url"]})
	}
	if o.Command == "status" && o.App == "" && binding["app_id"] == nil && o.Layer == "" {
		return finish("status", object{"api": api, "identity": identity, "credential_source": source, "dir": o.Root, "app": nil})
	}
	if appTarget {
		var target object
		var err error
		if o.AppPicker {
			if api != defaultAPI {
				fmt.Fprintln(r.errOut, "API:", textValue(api))
			}
			items, e := client.listApps(r.ctx, "")
			if e != nil {
				return result, e
			}
			if o.App != "" {
				items = slices.DeleteFunc(items, func(item any) bool { return obj(item)["slug"] != o.App })
			}
			canCreate := o.App == "" && team["app"] == nil && obj(identity["authentication"])["app_create"] == true
			saved := ""
			if api == binding["api_url"] {
				saved = str(binding["app_id"])
			}
			chosen, e := r.pickApp(items, canCreate, saved, o)
			if e != nil {
				return result, e
			}
			if chosen == nil {
				target, err = r.createApp(client, identity, o)
				if err == nil {
					defer func() {
						if result.Value == nil {
							fmt.Fprintln(r.errOut, "App created but not linked. Run:", o.linkHint(api, "id:"+str(target["app_id"])))
						}
					}()
				}
			} else {
				o.App = "id:" + str(chosen["id"])
				o.AppFlag = true
				if e := checkAppSelectors(o, binding, team); e != nil {
					return result, e
				}
			}
		}
		if automation {
			target, err = client.automationTarget(r.ctx, principal, o, binding, team)
		}
		if target == nil && err == nil {
			target, err = client.appTarget(r.ctx, o, binding, team)
			if r.ctx.Err() != nil {
				return result, commandError("cancelled", "Cancelled", 3)
			}
		}
		if err != nil {
			return result, err
		}
		target["api"], target["dir"] = api, o.Root
		if o.Command == "agent" {
			if automation || obj(obj(obj(identity["authentication"])["management"])["resources"])["agent_testing"] != true {
				return bad("permission_denied", "Use a personal token with agent_testing")
			}
			if implicitCustom && o.Args[0] == "test" {
				return result, explicitAPIRequired()
			}
			v, err := r.agentCheck(client, o, target)
			if err != nil {
				return result, err
			}
			return finish("agent "+o.Args[0], v)
		}
		if o.Output != "json" && (o.Command == "apply" || o.Command == "pull" || o.environmentCredentials() && o.Args[0] != "list") {
			writeEnvironmentTarget(r.errOut, target, o.Verbose)
		}
		if o.environmentCredentials() || o.Command == "automation-token" || o.Command == "model" || o.Command == "storage" || o.Command == "env" || o.Command == "dev" || o.stackCommand() {
			if o.Command != "plan" && binding["app_id"] != nil && (binding["app_id"] != obj(target["app"])["id"] || binding["api_url"] != api) {
				warning := "Using " + api + " " + str(obj(target["app"])["id"]) + " instead of the saved App for this command only."
				fmt.Fprintln(r.errOut, "Warning: "+textValue(warning))
				result.Warnings = append(result.Warnings, warning)
			}
			if o.Command == "automation-token" {
				if automation || obj(obj(obj(identity["authentication"])["management"])["resources"])["automation_tokens"] != true {
					return bad("permission_denied", "Use a personal token with automation_tokens")
				}
				v, err := r.automationToken(client, o, target)
				if err != nil {
					return result, err
				}
				return finish("automation-token "+o.Args[0], v)
			}
			if o.Command == "storage" {
				v, err := r.storage(client, o, target)
				if err != nil {
					return result, err
				}
				return finish("storage "+o.Args[0], v)
			}
			if o.Command == "model" || o.environmentCredentials() {
				grants := obj(obj(obj(identity["authentication"])["management"])["resources"])
				if o.Command == "model" {
					if o.Args[0] == "catalog" || o.Args[0] == "sample" {
						v, err := r.modelCatalog(client, o, target, team)
						if err != nil {
							return result, err
						}
						return finish("model "+o.Args[0], v)
					}
					if (o.Args[0] == "test" || o.Args[0] == "probe" || o.TestKey) && grants["agent_testing"] != true || o.Args[0] == "replace-key" && grants["provider_credentials"] != true {
						return bad("permission_denied", "Check agent_testing for tests and provider_credentials for key replacement")
					}
					if o.Args[0] == "probe" {
						if automation {
							return bad("permission_denied", "Use a personal token to test an unsaved Connection")
						}
						if implicitCustom {
							return result, explicitAPIRequired()
						}
						resolved := obj(target["environment"])
						graph, err := r.targetGraph(o, team, str(resolved["slug"]))
						if err != nil {
							return result, err
						}
						v, err := r.probeDraft(client, o, str(obj(target["app"])["id"]), str(resolved["id"]), graph, grants["provider_credentials"] == true)
						if err != nil {
							return result, err
						}
						return finish("model probe", v)
					}
					v, err := r.model(client, o, str(obj(target["app"])["id"]), str(obj(target["environment"])["id"]))
					if err != nil {
						return result, err
					}
					return finish("model "+o.Args[0], v)
				}
				if o.Command != webhookSecrets && grants["app_credentials"] != true {
					return bad("app_credentials_required", "Select a token with app_credentials")
				}
				if o.QuotasWrite && grants["quota_adjustments"] != true {
					return bad("permission_denied", "Issuing a quotas:write key requires quota_adjustments")
				}
				if (o.Command == webhookSecrets || o.WebhookName != "") && grants["webhook_secrets"] != true {
					return bad("permission_denied", "Signing secrets require webhook_secrets")
				}
				v, err := r.manageAppCredentials(client, o, str(obj(target["environment"])["id"]), str(obj(target["app"])["id"]))
				if err != nil {
					return result, err
				}
				v["environment_id"] = obj(target["environment"])["id"]
				if o.Channel != "" {
					v["channel"] = o.Channel
				}
				if o.Command == connect {
					return finish(connect, v)
				}
				return finish(o.Command+" "+o.Args[0], v)
			}
			if o.Command == "env" {
				v, err := r.mergeEnvironment(client, o, target)
				if err != nil {
					return result, err
				}
				return finish("env "+o.Args[0], v)
			}
			if o.Command == "pull" {
				files, hidden, err := r.pullEnvironment(client, o, target, team)
				if hidden {
					result.Warnings = append(result.Warnings, hiddenEndpoints)
				}
				if err != nil {
					return result, err
				}
				target["files"] = files
				return finish("pull", target)
			}
			if o.Command != "dev" {
				resolved := obj(target["environment"])
				graph, err := r.targetGraph(o, team, str(resolved["slug"]))
				if err != nil {
					return result, err
				}
				v, err := r.syncStack(client, o, str(obj(target["app"])["id"]), str(resolved["id"]), graph, implicitCustom)
				if err != nil {
					return result, err
				}
				if v["endpoints_hidden"] == true {
					result.Warnings = append(result.Warnings, hiddenEndpoints)
				}
				if o.Command == "plan" {
					return finish("plan", object{"target": target, "plan": v})
				}
				return finish("apply", v)
			}
			if implicitCustom {
				o.API = ""
			}
			v, err := r.dev(client, o, target, team, identity)
			if err != nil {
				return result, err
			}
			return finish("dev", v)
		}
		if o.Remote {
			app, env := str(obj(target["app"])["id"]), str(obj(target["environment"])["id"])
			stack, err := client.remoteTypes(r.ctx, app, env)
			if err != nil {
				return result, err
			}
			if !o.Check && binding["app_id"] != nil && (binding["app_id"] != app || binding["api_url"] != api) {
				warning := "Using " + api + " " + app + " / " + env + " instead of the saved App for this command only."
				if o.Output == "json" {
					result.Warnings = append(result.Warnings, warning)
				}
				fmt.Fprintln(r.errOut, "Warning: "+textValue(warning))
			}
			files, err := generateTypes(r.ctx, o, stack, team)
			if err != nil {
				return result, err
			}
			return finish(o.Command, object{"files": files, "checked": o.Check, "app_id": app, "environment_id": env})
		}
		if o.appInfo() {
			return finish("app info", target)
		}
		if o.Command == "link" {
			if binding["app_id"] != nil && (binding["app_id"] != obj(target["app"])["id"] || binding["api_url"] != api) {
				if err := r.confirm("Replace the directory binding with "+textValue(str(obj(target["organization"])["slug"])+"/"+str(obj(target["app"])["slug"]))+" at "+textValue(api)+"?", o, o.Yes); err != nil {
					return result, err
				}
			}
			if bindingRoot == nil {
				if err := os.MkdirAll(o.Root, 0700); err != nil {
					return result, err
				}
				bindingRoot, err = openStackDirectory(o.Root)
				if err != nil || bindingRoot == nil {
					return bad("binding_unavailable", "Cannot open Stack directory")
				}
				defer bindingRoot.Close()
			}
			changed, err := updateBinding(r.ctx, bindingRoot, binding, object{"api_url": api, "app_id": obj(target["app"])["id"]})
			if err != nil {
				return result, err
			}
			if changed && ignoreBinding(bindingRoot) != nil {
				result.Warnings = append(result.Warnings, ".gitignore could not be updated; binding was saved")
			}
		} else {
			target["identity"], target["credential_source"] = identity, source
			target["saved_app"], target["saved_api"] = binding["app_id"], binding["api_url"]
			target["override"] = binding["app_id"] != nil && (binding["api_url"] != api || binding["app_id"] != obj(target["app"])["id"])
		}
		return finish(o.Command, target)
	}
	if o.Command == "org" {
		items, err := client.pages(r.ctx, managementBase+"organizations")
		if err != nil {
			return result, err
		}
		return finish("org list", object{"api": api, "items": items})
	}
	return bad("command_invalid", "Unknown command")
}

func (r *runner) confirmRetry(o Options, a *APIError) error {
	fmt.Fprintln(r.errOut, "Outcome unknown. Leaving loses memory-only exact retry material; it does not cancel or roll back server effects.")
	if a.RetryAfter > 0 {
		d := time.Duration(a.RetryAfter * float64(time.Second))
		if d < 0 {
			d = time.Duration(1<<63 - 1)
		}
		if e := waitContext(r.ctx, d); e != nil {
			return commandError("cancelled", "Cancelled; outcome remains unknown", 3)
		}
	}
	return r.confirm("Retry the identical request/key/preconditions?", o, false)
}
