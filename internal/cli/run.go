package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
)

// Release artifacts can be built before their tag exists. Go installs carry the module version.
var releaseVersion string

func installedVersion() string {
	if releaseVersion != "" {
		return releaseVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// Main renders one version-1 envelope in JSON mode and returns its process exit.
func Main(ctx context.Context, args []string, env map[string]string, in *os.File, out, errOut io.Writer) int {
	o, e := parseOptions(args, env, isTerminal(in))
	selected := e == nil
	if o.Output != "json" && o.Help == "" && !o.NoColor && env["NO_COLOR"] == "" && env["TERM"] != "dumb" {
		out = terminalOutput(out)
		errOut = terminalOutput(errOut)
	}
	if o.Verbose && o.Output != "json" && selected && o.Help == "" && o.Command != "version" {
		fmt.Fprintf(errOut, "Command: %s; interactive: %t; directory: %s\n", textValue(o.Command), !o.NonInteractive, textValue(o.Root))
	}
	var result Result
	if e == nil {
		switch {
		case o.Help != "":
			result = Result{Command: o.Command, Value: o.Help, Warnings: []string{}}
		case o.Command == "version":
			result = Result{Command: o.Command, Value: object{"version": installedVersion()}, Warnings: []string{}}
		default:
			r := runner{ctx: ctx, in: in, errOut: errOut, env: env}
			result, e = r.run(o)
		}
	}
	if e == nil {
		if o.Output == "json" {
			fmt.Fprintln(out, wire(object{"version": 1, "command": result.Command, "ok": true, "result": result.Value, "warnings": result.Warnings}))
		} else {
			if s, ok := result.Value.(string); ok {
				fmt.Fprint(out, s)
				if !strings.HasSuffix(s, "\n") {
					fmt.Fprintln(out)
				}
			} else {
				// After link, the directory selects the new ID unless the shell overrides it.
				if _, override := env["AIMOUNT_PROJECT"]; result.Command == "link" && !override {
					o.Project = ""
				}
				if result.Command == "plan" || result.Command == "project list" || result.Command == "app list" || result.Command == "org list" {
					var text strings.Builder
					printText(&text, result, o)
					if _, err := pageText(ctx, in, out, env, o, text.String(), false); err != nil {
						return printFailure(o, true, args, err, out, errOut)
					}
				} else {
					printText(out, result, o)
				}
			}
			for _, w := range result.Warnings {
				fmt.Fprintln(errOut, "Warning: "+textValue(w))
			}
		}
		return 0
	}
	if result.API != defaultAPI && result.API != "" && o.API == "" {
		o.API = result.API
	}
	if o.Output != "json" && o.Command == "plan" && result.Project != nil {
		result.writeStackTarget(errOut, o)
	} else if result.Project != nil && o.Output != "json" && o.Command != "apply" && o.Command != "pull" {
		fmt.Fprintln(errOut, "Project:", projectLabel(result.Project, o.Verbose))
	}
	return printFailure(o, selected, args, e, out, errOut)
}

func printFailure(o Options, selected bool, args []string, e error, out, errOut io.Writer) int {
	exit, code := 1, "validation_failed"
	details := object{}
	var ce *CommandError
	var ae *APIError
	if errors.As(e, &ce) {
		exit, code = ce.Exit, ce.Code
		if ce.Details != nil {
			details = ce.Details
		}
	} else if errors.As(e, &ae) {
		code = ae.Code
		if (ae.Status == 409 || ae.Status == 412) && !ae.Unknown && ae.Code != "stack_prune_required" {
			exit = 2
		}
		details = object{"status": ae.Status, "unknown": ae.Unknown, "retry_after": ae.RetryAfter}
		if ae.CredentialID != "" {
			details["credential_id"] = ae.CredentialID
		}
		if len(ae.Fields) != 0 {
			details["fields"] = ae.Fields
		}
	}
	diagnostics := []Diagnostic{}
	var fe *FileError
	var aggregate *fileErrors
	if errors.As(e, &aggregate) {
		for _, v := range aggregate.Errors {
			if errors.As(v, &fe) {
				diagnostics = append(diagnostics, fe.Diagnostic)
			}
		}
	} else if errors.As(e, &fe) {
		diagnostics = append(diagnostics, fe.Diagnostic)
	}
	jsonMode := o.Output == "json"
	if !selected {
		// pflag can stop at an invalid option before reaching the last --json.
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "--json" {
				jsonMode = true
			} else if value, ok := strings.CutPrefix(arg, "--json="); ok {
				if enabled, err := strconv.ParseBool(value); err == nil {
					jsonMode = enabled
				}
			}
		}
	}
	if jsonMode {
		command := ""
		if selected {
			command = o.Command
			if slices.Contains([]string{"auth", "project", "org", "app", "model", apiKeys, webhookSecrets}, o.Command) {
				command += " " + o.Args[0]
			}
		}
		fmt.Fprintln(out, wire(object{"version": 1, "command": command, "ok": false, "error": object{"code": code, "message": e.Error(), "details": details}, "diagnostics": diagnostics}))
	} else {
		fmt.Fprintln(errOut, "Error: "+textValue(e.Error()))
		if o.Verbose {
			fmt.Fprintln(errOut, "Code:", textValue(code), "Exit:", exit)
			if status, ok := details["status"].(int); ok && status > 0 {
				fmt.Fprintln(errOut, "HTTP:", status)
			}
		}
		if code == "invalid_credential" || code == "unauthorized" {
			fmt.Fprintln(errOut, "Check AIMOUNT_ACCESS_TOKEN or run:", o.suggest("auth login", ""))
		}
		if ae != nil {
			for _, field := range ae.Fields {
				reason := field.Code
				if !o.Verbose {
					reason = strings.ReplaceAll(reason, "_", " ")
				}
				fmt.Fprintf(errOut, "  %s: %s\n", field.Path, reason)
			}
		}
	}
	return exit
}
