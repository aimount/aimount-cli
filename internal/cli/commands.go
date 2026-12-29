package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Result struct {
	Command         string
	Value           any
	Warnings        []string
	Next            string
	API             string
	OverrideWarning string
	Project         object // Resolved context for human output, never part of the JSON envelope.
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
			fmt.Fprintf(r.errOut, "%d. %s\n", i+1, projectLabel(m, o.Verbose))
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

// Export uses only primary slugs. Validate its staged graph before local publication.
func validateExportGraph(desired graph) error {
	included := func(kind, slug string) object {
		for _, r := range desired.group(kind) {
			if r["slug"] == slug {
				return r
			}
		}
		return nil
	}
	for _, kind := range []string{"model", "tool", "agent", "app"} {
		seen := map[string]bool{}
		for _, r := range desired.group(kind) {
			slug := str(r["slug"])
			if seen[slug] {
				return commandError("duplicate_identity", "Several definitions resolve to one resource", 1)
			}
			seen[slug] = true
		}
	}
	for _, a := range desired.Apps {
		s := obj(a["spec"])
		usable := func(kind, slug string) (object, error) {
			r := included(kind, slug)
			label := strings.ToUpper(kind[:1]) + kind[1:] + " " + slug
			if r == nil {
				return nil, commandError("incomplete_graph", "App "+str(a["slug"])+": "+label+" missing locally", 1)
			}
			if a["archived"] != true && r["archived"] == true {
				return nil, commandError("invalid_lifecycle", "App "+str(a["slug"])+": active App requires active "+label, 1)
			}
			return r, nil
		}
		for _, k := range slices.Sorted(maps.Keys(obj(s["models"]))) {
			if _, e := usable("model", str(obj(obj(obj(s["models"])[k])["model"])["slug"])); e != nil {
				return e
			}
		}
		agents := map[string]object{}
		for _, k := range slices.Sorted(maps.Keys(obj(s["agents"]))) {
			agent, e := usable("agent", str(obj(obj(obj(s["agents"])[k])["agent"])["slug"]))
			if e != nil {
				return e
			}
			agents[k] = agent
		}
		for _, p := range slices.Sorted(maps.Keys(obj(s["plans"]))) {
			rules := obj(obj(obj(s["plans"])[p])["agents"])
			for _, k := range slices.Sorted(maps.Keys(rules)) {
				for _, t := range objects(obj(obj(rules[k])["tools"])["allowed"]) {
					if !slices.ContainsFunc(objects(obj(agents[k]["spec"])["tools"]), func(r object) bool { return r["slug"] == t["slug"] }) {
						return commandError("incomplete_graph", "App "+str(a["slug"])+": Plan "+p+" Tool "+str(t["slug"])+" is not a Tool of local Agent "+k, 1)
					}
				}
			}
		}
	}
	for _, a := range desired.Agents {
		s := obj(a["spec"])
		for _, r := range objects(s["tools"]) {
			t := included("tool", str(r["slug"]))
			if t == nil {
				return commandError("incomplete_graph", "Agent "+str(a["slug"])+": Tool/Contract missing locally", 1)
			}
			if r["contract"] != nil {
				found := false
				for _, c := range objects(obj(t["spec"])["contracts"]) {
					found = found || c["name"] == r["contract"]
				}
				if !found {
					return commandError("incomplete_graph", "Agent "+str(a["slug"])+": Tool/Contract missing locally", 1)
				}
			}
		}
	}
	return nil
}
func pullLocators(g graph, locs map[string]string, bindings []object) (map[string]string, error) {
	bad := func() (map[string]string, error) {
		return nil, commandError("stack_binding_conflict", "Uncertain or changed locator parent correspondence; retry explicitly", 2)
	}
	ids := make(map[[2]string]string, len(bindings))
	for _, b := range bindings {
		k := [2]string{str(b["kind"]), str(b["slug"])}
		if _, exists := ids[k]; exists {
			return bad()
		}
		ids[k] = str(b["id"])
	}
	out := map[string]string{}
	for key, v := range locs {
		parts := strings.Split(key, "/")
		if len(parts) != 4 {
			return bad()
		}
		kind, alias, target, purpose := parts[0], parts[1], parts[2], parts[3]
		id := ids[[2]string{kind, alias}]
		if id == "" {
			continue
		}
		parent := ""
		for _, r := range g.group(kind) {
			slug := str(r["slug"])
			if ids[[2]string{kind, slug}] != id {
				continue
			}
			if parent != "" {
				return bad()
			}
			parent = slug
		}
		if parent == "" {
			return bad()
		}
		k := kind + "/" + parent + "/" + target + "/" + purpose
		if prior, ok := out[k]; ok && prior != v {
			return bad()
		}
		out[k] = v
	}
	return out, nil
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
	if o.Command == "pull" || o.Command == "plan" || o.Command == "apply" || offline || o.Remote {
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
			if o.NonInteractive || o.Command == "plan" || offline || o.Remote {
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
	if usesBinding(o) || appList || o.Command == "project" && o.Args[0] == "list" {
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
	if (o.environmentCredentials() || o.Command == "model" || o.Command == "env" || o.Command == "link" || o.Command == "status" || o.Command == "dev" || o.stackCommand() || o.appInfo() || o.Remote) && bindingRoot != nil {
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
	appTarget := o.environmentCredentials() || o.Command == "model" || o.Command == "env" || o.Command == "dev" || o.Remote || (o.Command == "status" || o.Command == "link") && (o.AppPicker || o.App != "" || o.Layer != "" || binding["app_id"] != nil || team["app"] != nil)
	if o.appInfo() {
		appTarget = len(o.Args) == 1 || o.App != "" || binding["app_id"] != nil || team["app"] != nil
		if appTarget && len(o.Args) > 1 && !appAddress(o.Args[1]) {
			return bad("app_required", "Provide an App as org/app or id:app_…")
		}
	}
	if o.stackCommand() {
		appTarget = o.App != "" || o.Layer != "" || binding["app_id"] != nil || team["app"] != nil || team["environment"] != nil
		if !appTarget && (o.AllowKeyDestinationChange || o.AllowAccessRemoval) {
			return bad("app_required", "Select an App for separate Stack approvals")
		}
		if !appTarget {
			if err := rejectEnvironmentStack(o.Root); err != nil {
				return result, err
			}
		}
	}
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
	} else if binding["app_id"] != nil && usesBinding(o) {
		return bad("binding_conflict", "Conflicting targets. Check the directory binding and explicit selectors.")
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
				message := "Local authorization removed. Server revocation was not confirmed. Check Personal access tokens in Aimount Cloud."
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
			return bad("interactive_login_required", "Supply AIMOUNT_ACCESS_TOKEN or run in an interactive terminal: "+o.suggest("auth login", ""))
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
		if id := str(obj(identity["authentication"])["pat_id"]); idValid(id, "pat") {
			grant.patID = id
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
	if token == "" || str(obj(identity["principal"])["user_id"]) == "" {
		return bad("authentication_required", "Not signed in. Run: "+o.suggest("auth login", ""))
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
			chosen, e := r.pickProject(items, canCreate, saved, o)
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
		if target == nil && err == nil {
			target, err = client.appTarget(r.ctx, o, binding, team)
		}
		if err != nil {
			return result, err
		}
		target["api"], target["dir"] = api, o.Root
		if o.environmentCredentials() || o.Command == "model" || o.Command == "env" || o.Command == "dev" || o.stackCommand() {
			if o.Command != "plan" && binding["app_id"] != nil && (binding["app_id"] != obj(target["app"])["id"] || binding["api_url"] != api) {
				warning := "Using " + api + " " + str(obj(target["app"])["id"]) + " instead of the saved App for this command only."
				fmt.Fprintln(r.errOut, "Warning: "+textValue(warning))
				result.Warnings = append(result.Warnings, warning)
			}
			if o.Command == "model" || o.environmentCredentials() {
				grants := obj(obj(obj(identity["authentication"])["management"])["resources"])
				if o.Command == "model" {
					if (o.Args[0] == "test" || o.TestKey) && grants["agent_testing"] != true || o.Args[0] == "replace-key" && grants["provider_credentials"] != true {
						return bad("permission_denied", "Check agent_testing for tests and provider_credentials for key replacement")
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
				if o.Output != "json" && o.Args[0] != "list" {
					row(r.errOut, "API", api)
					row(r.errOut, "Organization", projectLabel(obj(target["organization"]), o.Verbose))
					row(r.errOut, "App", projectLabel(obj(target["app"]), o.Verbose))
					row(r.errOut, "Environment", projectLabel(obj(target["environment"]), true))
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
				layer := ""
				slug := str(resolved["slug"])
				if _, e := os.Lstat(filepath.Join(o.Root, "environments", slug)); !os.IsNotExist(e) || obj(team["environments"])[slug] != nil {
					layer = slug
				}
				graph, config, err := buildEnvironment(r.ctx, o.Root, layer)
				if err != nil {
					return result, err
				}
				if wire(team) != wire(config) {
					return bad("local_changed", "Stack settings changed; retry explicitly")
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
	if o.Output != "json" && api != defaultAPI && (o.Command == "link" || o.Command == "project" && o.Args[0] == "create") && !o.NonInteractive {
		fmt.Fprintln(r.errOut, "API:", textValue(api))
	}
	if o.Command == "project" {
		if o.Args[0] == "create" {
			project, err := r.createProject(client, identity, nil, o)
			if err != nil {
				return result, err
			}
			return finish("project create", object{"api": api, "organization_id": project["organization_id"], "project": project})
		}
		var organization string
		if o.Organization != "" {
			organization, e = client.organizationID(r.ctx, o, o.Organization)
			if e != nil {
				return result, e
			}
		}
		items, err := client.projects(r.ctx, o, organization)
		if err != nil {
			return result, err
		}
		return finish("project list", object{"api": api, "items": items, "saved_project": binding["project_id"], "saved_api": binding["api_url"]})
	}
	saved := str(binding["project_id"])
	if binding["api_url"] != api {
		saved = ""
	}
	selected := projectTarget{id: saved}
	if o.Project != "" || o.Command == "link" {
		selected, e = r.resolveProject(client, o, identity, saved)
		if e != nil {
			return result, e
		}
	}
	projectID := selected.id
	if selected.created {
		defer func() {
			if result.Value == nil {
				fmt.Fprintln(r.errOut, "Project created but not linked. Run:", o.linkHint(api, "id:"+projectID))
			}
		}()
	}
	if projectID == "" {
		if o.Command == "status" {
			return finish("status", object{"api": api, "identity": identity, "credential_source": source, "dir": o.Root, "saved_project": binding["project_id"], "saved_api": binding["api_url"], "project": nil})
		}
		return bad("project_required", "No Project selected. Specify --project or run: "+o.linkHint(api, ""))
	}
	if !idValid(projectID, "prj") {
		return result, &APIError{Status: 200, Code: "invalid_response"}
	}
	project, e := client.request(r.ctx, "GET", "/v0/projects/"+projectID, "", "")
	if r.ctx.Err() != nil {
		return result, commandError("cancelled", "Cancelled", 3)
	}
	if e != nil {
		if failure, ok := e.(*APIError); ok && (failure.Status == 403 || failure.Status == 404) {
			next := "org list"
			if selected.organization != "" {
				next = "project list --org id:" + selected.organization
			}
			return result, fmt.Errorf("Project: %w Check access with: %s", failure, o.suggest(next, ""))
		}
		return result, e
	}
	if selected.organization != "" && selected.organization != project["organization_id"] {
		return result, &APIError{Status: 200, Code: "invalid_response"}
	}
	if project["status"] != "active" {
		return bad("project_unavailable", "Target Project is inactive")
	}
	result.Project = project
	differs := binding["project_id"] != nil && saved != projectID
	if differs && slices.Contains([]string{"status", "plan", "apply", "pull", "link"}, o.Command) {
		var linked string
		if saved != "" && (o.Command == "apply" || o.Command == "link" || o.Command == "pull") {
			// Only actions need the previous label. Never query a different installation for it.
			previous, err := client.request(r.ctx, "GET", "/v0/projects/"+saved, "", "")
			if r.ctx.Err() != nil {
				return result, commandError("cancelled", "Cancelled", 3)
			}
			linked = "Unavailable"
			if err == nil && previous["status"] == "active" {
				linked = qualifiedName(previous)
			}
		}
		result.OverrideWarning = targetWarning(api, str(binding["api_url"]), linked, project)
	}
	projectSource := "local binding"
	if o.Project != "" {
		projectSource = "--project/AIMOUNT_PROJECT"
	} else if o.Command == "link" {
		projectSource = "interactive"
	}
	target := object{"api": api, "project": project, "prune": o.Prune, "project_source": projectSource, "credential_source": source}
	path := "/v0/projects/" + projectID + "/stack"
	if o.Command == "status" {
		v := maps.Clone(target)
		v["identity"] = identity
		v["dir"] = o.Root
		v["saved_api"] = binding["api_url"]
		v["saved_project"] = binding["project_id"]
		return finish("status", v)
	}
	if o.Command == "app" {
		slug := o.Args[1]
		bindings, e := client.discoveryBindings(r.ctx, path+"/bindings")
		if e != nil {
			return result, e
		}
		var app string
		for _, binding := range bindings {
			if binding["kind"] == "app" && (binding["slug"] == slug || "id:"+str(binding["id"]) == slug) {
				app = str(binding["id"])
				break
			}
		}
		if app == "" {
			return bad("app_not_found", "App "+slug+" not found in this Project. Check the App selector and target: "+o.suggest("status", projectID))
		}
		return finish("app info", object{"app_id": app, "selector": slug, "project": project, "api": api})
	}
	if o.Command == "link" {
		if differs {
			if o.Output != "json" {
				fmt.Fprint(r.errOut, result.OverrideWarning)
			}
			if e = r.confirm("Replace this directory binding?", o, o.Yes); e != nil {
				return result, e
			}
		}
		if bindingRoot == nil {
			if e = os.MkdirAll(o.Root, 0700); e != nil {
				return bad("binding_unavailable", "Cannot create Stack directory")
			}
			bindingRoot, e = openStackDirectory(o.Root)
			if e != nil || bindingRoot == nil {
				return bad("binding_unavailable", "Cannot open Stack directory")
			}
			defer bindingRoot.Close()
		}
		changed, err := updateBinding(r.ctx, bindingRoot, binding, object{"api_url": api, "project_id": projectID})
		if err != nil {
			return result, err
		}
		if changed && ignoreBinding(bindingRoot) != nil {
			result.Warnings = append(result.Warnings, ".gitignore could not be updated; binding was saved")
		}
		return finish("link", target)
	}
	if o.Output != "json" && (o.Command == "apply" || o.Command == "pull") {
		result.writeStackTarget(r.errOut, o)
	}
	if o.Command == "pull" {
		var baseline object
		files, e := replaceRoot(r.ctx, o.Root, func(local pullSnapshot) (map[string]string, error) {

			if local.legacyPath != "" {
				return nil, &FileError{Diagnostic{"legacy_fields", "schema", local.legacyPath, "Legacy Stack YAML; manually rename root name to slug and spec.display_name to spec.name where present, keep var unchanged, then retry pull"}}
			}
			if len(local.locators) > 0 {
				var err error
				baseline, err = client.request(r.ctx, "GET", path+"/bindings", "", "")
				if err != nil {
					return nil, err
				}
			}
			g, e := client.stack(r.ctx, projectID)
			if e != nil {
				return nil, e
			}
			locs := local.locators
			if baseline != nil {
				locs, e = pullLocators(g, local.locators, objects(baseline["bindings"]))
				if e != nil {
					return nil, e
				}
			}
			files, err := render(g, locs)
			if err != nil {
				return nil, err
			}
			if err := r.reviewPull(o, local.files, files); err != nil {
				return nil, err
			}
			return files, nil
		}, func(stage string) error {
			staged, e := load(stage, nil, true)
			if e != nil {
				return e
			}
			if e := validateExportGraph(staged); e != nil {
				return e
			}
			if baseline != nil {
				fresh, e := client.request(r.ctx, "GET", path+"/bindings", "", "")
				if e != nil {
					return e
				}
				if wire(fresh["bindings"]) != wire(baseline["bindings"]) {
					return commandError("stack_binding_conflict", "Changed locator parent correspondence; retry explicitly", 2)
				}
			}
			return nil
		})
		if e != nil {
			return result, e
		}
		names := append([]string{}, slices.Sorted(maps.Keys(files))...)
		v := maps.Clone(target)
		v["files"] = names
		return finish("pull", v)
	}
	loaded, e := load(o.Root, r.env, false)
	if e != nil {
		return result, e
	}
	plan, needed, e := r.planStack(o, client, path, loaded, project, implicitCustom)
	if e != nil {
		return result, e
	}
	if o.Command == "plan" {
		return finish("plan", object{"target": target, "plan": plan})
	}
	if o.Command != "apply" {
		return bad("command_invalid", "Unsupported command")
	}
	if e = checkRequired(needed, r.env, o.NonInteractive); e != nil {
		return result, e
	}
	if len(list(plan["changes"])) > 0 {
		if e = r.confirm("Apply these changes?", o, o.Yes); e != nil {
			return result, e
		}
	}
	if e = r.fillSecrets(needed, o, client.token); e != nil {
		return result, e
	}
	serverTime, e := client.serverTime()
	if e != nil {
		return result, e
	}
	key := "s1." + strconv.FormatInt(serverTime, 10) + "." + uuid()
	body := wire(object{"graph": loaded, "prune": o.Prune, "read_set": plan["read_set"]})
	if len(body) > 16<<20 {
		return bad("payload_too_large", "Stack with supplied credentials exceeds 16 MiB")
	}
	for {
		ack, e := client.request(r.ctx, "POST", path+"/apply", body, key)
		if e == nil {
			v := maps.Clone(target)
			out := object{"target": v}
			for k, v := range ack {
				out[k] = v
			}
			if ack["changed"] == true {
				if slug := createdActiveApp(loaded.Apps, objects(plan["changes"])); slug != "" {
					result.Next = o.next("app connect "+slug, project)
				}
			}
			return finish("apply", out)
		}
		a, ok := e.(*APIError)
		if !ok || !a.Unknown || o.NonInteractive {
			return result, e
		}
		if err := r.confirmRetry(o, a); err != nil {
			return result, err
		}
	}
}

func createdActiveApp(apps, changes []object) string {
	var slug string
	for _, app := range apps {
		if app["archived"] == true {
			continue
		}
		if slug != "" {
			return ""
		}
		slug = str(app["slug"])
	}
	for _, change := range changes {
		if change["kind"] == "app" && change["operation"] == "CREATE" && change["slug"] == slug && change["archived"] != true {
			return slug
		}
	}
	return ""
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
