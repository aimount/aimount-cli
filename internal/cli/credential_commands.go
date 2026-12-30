package cli

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

const (
	apiKeys        = "app api-key"
	webhookSecrets = "app webhook-secret"
	connect        = "app connect"
)

func validCredentialName(s string) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 256 && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}

func (o Options) environmentCredentials() bool {
	return o.Command == connect || o.Command == apiKeys || o.Command == webhookSecrets
}

func addCredentialCommands(app *cobra.Command, o *Options, inputs map[string]*stringOption) {
	add := func(parent *cobra.Command, command, action, summary string) {
		cmd := &cobra.Command{Use: action + " <app>", Short: summary + " (org/app or id:app_…)"}
		parent.AddCommand(cmd)
		cmd.Flags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
		if command == webhookSecrets || command == connect {
			cmd.Flags().Var(&stringOption{target: &o.Channel}, "channel", "Signing channel: tools (default) or events")
		}
		if command == connect || command == apiKeys && action == "create" {
			cmd.Flags().BoolVar(&o.QuotasWrite, "quotas-write", false, "Grant quotas:write to the new App API key (requires quota_adjustments)")
		}
		flag := func(name, shorthand, usage string, target *string) {
			input := &stringOption{target: target}
			inputs[cmd.CommandPath()+"/"+name] = input
			cmd.Flags().VarP(input, name, shorthand, usage)
		}
		switch action {
		case "revoke":
			cmd.Use += " [credential-id]"
		case "connect":
			cmd.Example = "  aimount app connect acme/storefront --env production -o .env.local --name 'Production backend' --yes"
			flag("name", "", "Name for a missing App API key", &o.CredentialName)
			flag("webhook-name", "", "Request a missing signing secret for the selected channel", &o.WebhookName)
			flag("out", "o", "New or existing dotenv file (required without prompts)", &o.SecretFile)
		case "create":
			flag("name", "", "Human-readable name (required without prompts)", &o.CredentialName)
			flag("out", "o", "New private file for the one-time value (required without prompts)", &o.SecretFile)
		}
		cmd.RunE = func(_ *cobra.Command, args []string) error {
			if o.Channel != "" && o.Channel != "events" && o.Channel != "tools" {
				return commandError("command_invalid", "Use --channel tools or --channel events", 1)
			}
			if command != apiKeys && o.Channel == "" {
				o.Channel = "tools"
			}
			if len(args) != 1 && !(action == "revoke" && len(args) == 2) || !appAddress(args[0]) {
				return commandError("command_invalid", "Provide org/app or id:app_… after the action; only revoke accepts a second argument", 1)
			}
			if len(args) == 2 {
				args[1] = strings.TrimPrefix(args[1], "id:")
				if !credentialIDValid(args[1]) {
					return commandError("command_invalid", "Provide an exact credential ID", 1)
				}
			}
			if o.CredentialName != "" && !validCredentialName(o.CredentialName) || o.WebhookName != "" && !validCredentialName(o.WebhookName) {
				return invalidCredentialName()
			}
			o.Command, o.App, o.Args = command, args[0], append([]string{action}, args[1:]...)
			return nil
		}
	}
	add(app, connect, "connect", "Prepare backend settings")
	for _, group := range []struct{ command, label string }{{apiKeys, "App API keys"}, {webhookSecrets, "webhook signing secrets"}} {
		parent := &cobra.Command{Use: strings.TrimPrefix(group.command, "app "), Short: "Manage " + group.label, Args: app.Args, RunE: app.RunE}
		app.AddCommand(parent)
		add(parent, group.command, "list", "List safe metadata")
		add(parent, group.command, "create", "Issue a named credential once")
		add(parent, group.command, "revoke", "Revoke by ID or interactive selection")
	}
}

func invalidCredentialName() error {
	return commandError("command_invalid", "Provide a name with 1–256 characters, no control characters or surrounding whitespace", 1)
}

func validateCredentialOptions(o Options) error {
	if !o.NonInteractive || o.Command != apiKeys && o.Command != webhookSecrets && o.Command != connect {
		return nil
	}
	switch o.Args[0] {
	case "create", "connect":
		if o.SecretFile == "" {
			return commandError("command_invalid", "Provide --out when running without prompts", 1)
		}
		if o.Command != connect && o.CredentialName == "" {
			return commandError("command_invalid", "Provide --name when running without prompts", 1)
		}
	case "revoke":
		if len(o.Args) != 2 {
			return commandError("command_invalid", "Provide a credential ID when running without prompts", 1)
		}
	}
	return nil
}
