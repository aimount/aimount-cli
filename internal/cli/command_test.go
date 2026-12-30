package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineCommandHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := globalDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("not JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "Available Commands:"},
		{[]string{"-h"}, "Available Commands:"},
		{[]string{"--help"}, "Available Commands:"},
		{[]string{"auth"}, "login"},
		{[]string{"auth", "-h"}, "logout"},
		{[]string{"auth", "login", "--help"}, "aimount auth login"},
		{[]string{"app"}, "list"},
		{[]string{"help", "auth"}, "login"},
		{[]string{"apply", "--help"}, "--yes"},
		{[]string{"completion", "--help"}, "zsh"},
		{[]string{"app"}, "info"},
		{[]string{"app", "info", "--help"}, "info [org/app | id:app_…]"},
		{[]string{"status", "--help"}, "aimount status"},
		{[]string{"apply", "--help"}, "--require-empty"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			exit := Main(context.Background(), tc.args, map[string]string{"AIMOUNT_API_URL": "", "AIMOUNT_ACCESS_TOKEN": ""}, os.Stdin, &out, &stderr)
			if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "Usage:") || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
			}
		})
	}
}

func TestHelpAndParseErrorsUseOneJSONEnvelope(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"auth", "--help", "--json"}, true},
		{[]string{"help", "apply", "--json"}, true},
		{[]string{"plan", "--unsupported", "--json"}, false},
		{[]string{"plan", "--unsupported=synthetic-private", "--json=1"}, false},
		{[]string{"--json=false", "--invalid", "--json=True", "--", "--json=0"}, false},
		{[]string{"--https://synthetic-private@example.test", "--json"}, false},
		{[]string{"auth", "synthetic-private", "--json"}, false},
		{[]string{"app", "info", "synthetic-private", "--json"}, false},
	} {
		var out, stderr bytes.Buffer
		exit := Main(context.Background(), tc.args, nil, os.Stdin, &out, &stderr)
		var envelope object
		if json.Unmarshal(out.Bytes(), &envelope) != nil || envelope["version"] != float64(1) || envelope["ok"] != tc.ok || stderr.Len() != 0 || (exit == 0) != tc.ok {
			t.Fatalf("args=%v exit=%d stdout=%s stderr=%s", tc.args, exit, &out, &stderr)
		}
		if strings.Contains(out.String(), "synthetic-private") {
			t.Fatal("invalid argument disclosed")
		}
	}
}

func TestCobraFlagCompatibility(t *testing.T) {
	o, err := parseOptions([]string{"--dir", ".", "--api-url=https://API.example:443", "--json", "status"}, nil, true)
	if err != nil || o.Command != "status" || o.API != "https://api.example" || !o.NonInteractive {
		t.Fatal(o, err)
	}
	for _, args := range [][]string{
		{"plan", "--dir", "a", "--dir", "b"},
		{"--api-url", "https://example.test", "status", "--api-url=https://example.test"},
		{"plan", "--dir="},
		{"plan", "--api-url", ""},
		{"auth", "login", "--application-credentials"},
		{"status", "--prune"},
		{"status", "--prune=false"},
		{"--force=false", "plan"},
		{"plan", "--prune"},
		{"apply", "--force"},
		{"status", "extra"},
		{"plan", "--dir", "--app"},
		{"plan", "--require-empty"},
		{"apply", "--require-empty", "--prune"},
		{"apply", "--stack"},
		{"status", "--stack"},
		{"app", "info", "--app", "id:app_0123456789ABCDEF", "acme/store"},
		{"app", "info", "first", "second"},
	} {
		if _, err := parseOptions(args, nil, false); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCredentialNameArguments(t *testing.T) {
	for _, group := range []string{"api-key", "webhook-secret"} {
		for _, args := range [][]string{
			{"create", "shop", "-o", "value"},
			{"create", "shop", "-o", "value", "--name", " invalid"},
			{"create", "shop", "-o", "value", "--name", "one", "--name", "two"},
			{"create", "shop", "--name", "one"},
			{"list", "shop", "--name", "one"},
			{"list"},
			{"rotate", "shop"},
			{"revoke", "shop"},
			{"revoke", "shop", "--name", "backend"},
			{"revoke", "shop", "0000000000000001", "--name", "one"},
			{"revoke", "shop", "--id", "0000000000000001"},
		} {
			if _, err := parseOptions(append([]string{"app", group}, args...), nil, false); err == nil {
				t.Errorf("%s accepted %v", group, args)
			}
		}
		for _, args := range [][]string{{"create", "acme/shop"}, {"revoke", "acme/shop"}, {"list", "id:app_0000000000000001"}, {"create", "acme/shop", "-o", "new", "--name", "Мой backend"}} {
			if _, err := parseOptions(append([]string{"app", group}, args...), nil, true); err != nil {
				t.Errorf("refused %s %v: %v", group, args, err)
			}
		}
	}
	for _, args := range [][]string{{"app", "connect", "shop"}, {"app", "api-key", "create", "shop", "--name", "Backend"}} {
		if _, err := parseOptions(args, map[string]string{"CI": "true"}, true); err == nil {
			t.Error("CI permitted missing --out")
		}
	}
}

func TestScopedFlagsKeepInterspersedPlacement(t *testing.T) {
	for _, args := range [][]string{
		{"apply", "--prune"},
		{"--yes", "apply", "--prune"},
		{"--yes", "pull"},
		{"--yes", "link"},
	} {
		if o, err := parseOptions(args, nil, false); err != nil || !(o.Prune || o.Yes) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestSafeCommandSuggestions(t *testing.T) {
	var out, stderr bytes.Buffer
	code := Main(context.Background(), []string{"aplpy"}, nil, os.Stdin, &out, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "apply") || strings.Contains(stderr.String(), "aplpy") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
}

func TestUnknownRootCommandKeepsValidationCode(t *testing.T) {
	var out, stderr bytes.Buffer
	code := Main(context.Background(), []string{"unknown", "--json"}, nil, os.Stdin, &out, &stderr)
	var envelope object
	if json.Unmarshal(out.Bytes(), &envelope) != nil || code != 1 || obj(envelope["error"])["code"] != "validation_failed" || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
}

func TestAllHumanSummaries(t *testing.T) {
	target := object{"api": "https://api.example.test", "app": object{"id": "app_0123456789ABCDEF", "name": "Pet Care"}}
	for _, tc := range []struct {
		result Result
		want   string
	}{
		{Result{Command: "auth login", Value: object{"identity": object{"principal": object{"user_id": "usr_0123456789ABCDEF"}}}}, "Signed in"},
		{Result{Command: "auth logout", Value: object{"api": "https://api.example.test", "revocation": "revoked"}}, "Saved CLI session revoked and removed"},
		{Result{Command: "auth logout", Value: object{"api": "https://api.example.test", "revocation": "missing"}}, "No saved CLI session"},
		{Result{Command: "link", Value: target}, "App linked"},
		{Result{Command: "status", Value: object{"api": "https://api.example.test"}}, "aimount link"},
		{Result{Command: "app list", Value: object{"items": []any{}}}, "No active Apps"},
		{Result{Command: "pull", Value: object{"files": []string{"tools/pets.yaml"}}}, "Pulled 1 managed files"},
		{Result{Command: "apply", Value: object{"target": target, "changed": true, "resources": []any{object{"operation": "CREATE", "kind": "tool", "id": "tol_0123456789ABCDEF"}}}}, "Stack applied"},
		{Result{Command: "apply", Value: object{"target": target, "changed": false}}, "No changes. Your Stack is up to date."},
		{Result{Command: "plan", API: str(target["api"]), Value: object{"target": target, "plan": object{"changes": []any{}}}}, "Pet Care"},
	} {
		var out bytes.Buffer
		printText(&out, tc.result, Options{Command: tc.result.Command})
		if !strings.Contains(out.String(), tc.want) || strings.HasPrefix(out.String(), "{") {
			t.Errorf("%s: %s", tc.result.Command, &out)
		}
	}
	if got := textValue("line\n\x1b[31m\u009b\t"); got != "line\\u000a\\u001b[31m\\u009b\\u0009" {
		t.Fatalf("unsafe text: %q", got)
	}
}

func TestTextErrorsAreReadableAndSafe(t *testing.T) {
	for _, args := range [][]string{
		{"status", "--unsupported"},
		{"plan", "--", "--json"},
		{"--json", "--json=false", "--invalid"},
		{"--json", "--invalid=synthetic-private", "--json=0"},
	} {
		var out, stderr bytes.Buffer
		exit := Main(t.Context(), args, nil, os.Stdin, &out, &stderr)
		if exit != 1 || out.Len() != 0 || !strings.HasPrefix(stderr.String(), "Error: ") || strings.Contains(stderr.String(), "synthetic-private") {
			t.Errorf("args=%q exit=%d stdout=%s stderr=%s", args, exit, &out, &stderr)
		}
	}
}

func TestCompletionIsOffline(t *testing.T) {
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), []string{"completion", "zsh"}, map[string]string{"AIMOUNT_API_URL": ""}, os.Stdin, &out, &stderr)
	if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "#compdef aimount") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
	}
}

func TestCompletionProtocolKeepsDirectiveLast(t *testing.T) {
	var out, stderr bytes.Buffer
	exit := Main(context.Background(), []string{"__complete", "auth", ""}, nil, os.Stdin, &out, &stderr)
	if exit != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "login\t") || !strings.HasSuffix(out.String(), ":4\n") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", exit, &out, &stderr)
	}
}

func TestCompletionShorthands(t *testing.T) {
	// Cobra also sends completion errors directly to stderr and its debug file.
	debug := filepath.Join(t.TempDir(), "completion-debug")
	t.Setenv("BASH_COMP_DEBUG_FILE", debug)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"plan", "-d", ""}, ":0\n"},
		{[]string{"plan", "-dstack", ""}, ":0\n"},
		{[]string{"app", "connect", "store", "-o", ""}, ":0\n"},
		{[]string{"app", "connect", "store", "-o.env", ""}, ":0\n"},
		{[]string{"apply", "-y", ""}, ":0\n"},
		{[]string{"apply", "-ydstack", ""}, ":0\n"},
		{[]string{"plan", "-o", ""}, ":1\n"},
		{[]string{"plan", "-osynthetic-private", ""}, ":1\n"},
		{[]string{"plan", "-dstack", "-dsynthetic-private", ""}, ":1\n"},
		{[]string{"plan", "-synthetic-private", ""}, ":1\n"},
	} {
		var out, stderr bytes.Buffer
		exit := Main(t.Context(), append([]string{"__complete"}, tc.args...), nil, os.Stdin, &out, &stderr)
		if exit != 0 || stderr.Len() != 0 || out.String() != tc.want {
			t.Errorf("args=%q exit=%d stdout=%q stderr=%q", tc.args, exit, &out, &stderr)
		}
	}
	if data, err := os.ReadFile(debug); err == nil && len(data) != 0 {
		t.Error("unexpected Cobra completion diagnostics")
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
