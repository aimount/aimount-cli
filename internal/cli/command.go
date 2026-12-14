package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// A string option is explicit input: empty and repeated values are not defaults.
type stringOption struct {
	target *string
	set    bool
	replay bool
}

func (v *stringOption) String() string { return *v.target }
func (v *stringOption) Type() string   { return "string" }
func (v *stringOption) Set(value string) error {
	if v.set && !v.replay || value == "" || strings.HasPrefix(value, "--") {
		return errors.New("provide one nonempty value")
	}
	v.set = true
	*v.target = value
	return nil
}

func parseOptions(args []string, env map[string]string, tty bool) (Options, error) {
	o := Options{Root: ".", Output: "text"}
	var output bytes.Buffer
	root := &cobra.Command{
		Use: "aimount", Short: "Manage Aimount App resources as a declarative Stack",
		Long:          "Manage Models, Tools, Agents and Apps in an existing Project.\nUse pull to export configuration, plan to review changes, and apply to save them.",
		Example:       "  aimount auth login\n  aimount link --project id:prj_0000000000000001 --dir ./stack\n  aimount pull --dir ./stack\n  aimount plan --dir ./stack",
		SilenceErrors: true, SilenceUsage: true,
		SuggestionsMinimumDistance: 2,
		CompletionOptions:          cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.SetOut(&output)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{}, args...))
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		var invalid *pflag.InvalidValueError
		var missing *pflag.ValueRequiredError
		switch {
		case errors.As(err, &invalid):
			return fmt.Errorf("invalid --%s: provide one valid value", invalid.GetFlag().Name)
		case errors.As(err, &missing):
			return fmt.Errorf("--%s requires a value", missing.GetFlag().Name)
		default:
			return errors.New("unsupported option; run the command with --help")
		}
	})
	flags := root.PersistentFlags()
	inputs := map[string]*stringOption{}
	for _, f := range []struct {
		name, usage string
		target      *string
	}{

		{"api-url", "App API HTTPS URL (or AIMOUNT_API_URL)", &o.API},
		{"project", "Project slug, org/project or id:prj_… (or AIMOUNT_PROJECT / local binding)", &o.Project},
	} {
		input := &stringOption{target: f.target}
		inputs[f.name] = input
		flags.Var(input, f.name, f.usage)
	}
	flags.BoolVar(&o.NonInteractive, "non-interactive", false, "Never prompt; fail when confirmation is required")
	inputs["dir"] = &stringOption{target: &o.Root}
	flags.VarP(inputs["dir"], "dir", "d", "Stack directory (default: ./aimount if present, otherwise .)")
	flags.BoolVar(&o.NoColor, "no-color", false, "Disable terminal colors")
	flags.BoolVar(&o.Verbose, "verbose", false, "Show additional diagnostics without secrets")
	var jsonOutput bool
	flags.BoolVar(&jsonOutput, "json", false, "Write one JSON document and never prompt")
	flags.BoolVarP(&o.Yes, "yes", "y", false, "Confirm the requested operation; never implies --prune")
	noArgs := func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			message := "Unexpected arguments. Run '" + cmd.CommandPath() + " --help' for usage."
			if cmd.HasSubCommands() {
				if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
					message += " Did you mean: " + strings.Join(suggestions, ", ") + "?"
				}
			}
			if cmd == root {
				return errors.New(message)
			}
			return commandError("command_invalid", message, 1)
		}
		return nil
	}
	leaf := func(parent *cobra.Command, name, short, example string) *cobra.Command {
		cmd := &cobra.Command{Use: name, Short: short, Example: example, Args: noArgs}
		cmd.RunE = func(_ *cobra.Command, args []string) error {
			o.Command, o.Args = name, args
			if parent != root {
				o.Command, o.Args = parent.Name(), append([]string{name}, args...)
			}
			return nil
		}
		parent.AddCommand(cmd)
		return cmd
	}
	group := func(name, short string) *cobra.Command {
		cmd := &cobra.Command{Use: name, Short: short, Args: noArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
		cmd.SuggestionsMinimumDistance = 2
		root.AddCommand(cmd)
		return cmd
	}
	root.Args = noArgs
	root.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	auth := group("auth", "Sign in and manage local App authorization")
	leaf(auth, "login", "Sign in through your browser and approve App credential management", "  aimount auth login\n  aimount auth login --api-url https://api.aimount.io")
	for _, name := range []string{"runtime-keys", "webhook-secrets"} {
		credentials := group(name, "Manage App "+strings.ReplaceAll(name, "-", " "))
		for _, action := range []string{"create", "list", "revoke"} {
			cmd := leaf(credentials, action, action+" App "+strings.ReplaceAll(name, "-", " "), "")
			for _, f := range []struct {
				name, usage string
				target      *string
			}{
				{"app", "App slug or alias in the target Project (required)", &o.App},
				{"expect-app-id", "Refuse if the slug resolves to a different App ID", &o.ExpectedAppID},
				{"secret-file", "New file to receive the one-time secret (required)", &o.SecretFile},
				{"name", "Credential name (required for create; alternative to the ID for revoke)", &o.CredentialName},
			} {
				if f.name == "secret-file" && action != "create" || f.name == "name" && action == "list" {
					continue
				}
				input := &stringOption{target: f.target}
				inputs[cmd.CommandPath()+"/"+f.name] = input
				cmd.Flags().Var(input, f.name, f.usage)
			}
			if action == "revoke" {
				cmd.Use = "revoke (<credential-id> | --name <name>)"
			}
			cmd.Args = func(cmd *cobra.Command, args []string) error {
				if action == "revoke" {
					byID := len(args) == 1 && credentialIDValid(args[0]) && !cmd.Flags().Changed("name")
					byName := len(args) == 0 && nameRE.MatchString(o.CredentialName)
					if !byID && !byName {
						return commandError("command_invalid", "Provide either one exact credential ID or a valid --name, not both", 1)
					}
				} else if err := noArgs(cmd, args); err != nil {
					return err
				}
				if !nameRE.MatchString(o.App) {
					return commandError("command_invalid", "Provide a valid --app slug", 1)
				}
				if o.ExpectedAppID != "" && !idValid(o.ExpectedAppID, "app") {
					return commandError("command_invalid", "Provide a valid --expect-app-id", 1)
				}
				if action == "create" && o.SecretFile == "" {
					return commandError("command_invalid", "Provide --secret-file", 1)
				}
				if action == "create" && !nameRE.MatchString(o.CredentialName) {
					return commandError("command_invalid", "Provide a valid credential --name", 1)
				}
				return nil
			}
		}
	}
	leaf(auth, "logout", "Remove local authorization for the selected API", "")
	org := group("org", "List or select an Organization")
	leaf(org, "list", "List Organizations and roles", "")
	selectOrg := leaf(org, "switch", "Select an Organization", "  aimount org switch acme")
	selectOrg.Use = "switch [slug|id:org_…]"
	selectOrg.Args = cobra.MaximumNArgs(1)
	project := group("project", "Manage Projects in an Organization")
	projects := leaf(project, "list", "List active Projects", "  aimount project list --org acme")
	inputs["org"] = &stringOption{target: &o.Organization}
	projects.Flags().Var(inputs["org"], "org", "Organization slug or id:org_… for this call")
	link := leaf(root, "link", "Bind a directory to a Project", "  aimount link acme/store -d ./stack")
	link.Use = "link [project]"
	link.Args = cobra.MaximumNArgs(1)
	leaf(root, "unlink", "Remove the local Project binding", "")
	leaf(root, "status", "Show sign-in, permissions, directory and Project context", "")
	app := group("app", "Inspect an App and manage its integration")
	info := leaf(app, "info", "Show an App summary", "  aimount app info storefront")
	info.Use = "info <slug|id:app_…>"
	info.Args = func(_ *cobra.Command, args []string) error {
		if len(args) != 1 || !validSelector(args[0], "app") {
			return commandError("command_invalid", "Provide an App slug or id:app_…", 1)
		}
		return nil
	}
	leaf(root, "plan", "Preview the complete Stack including deletions", "  aimount plan")
	apply := leaf(root, "apply", "Review and apply the complete Stack", "  aimount apply")
	apply.Flags().BoolVar(&o.Prune, "prune", false, "Allow irreversible deletion of omitted resources and owned data")
	apply.Flags().BoolVar(&o.RequireEmpty, "require-empty", false, "Require an empty Project")
	pull := leaf(root, "pull", "Review and export the Project Stack into local YAML files", "  aimount pull")
	pull.Flags().BoolVar(&o.Recover, "recover", false, "Recover an interrupted local pull without contacting the API")
	root.SetHelpCommand(&cobra.Command{
		Use: "help [command]", Short: "Help about any command",
		RunE: func(_ *cobra.Command, args []string) error {
			cmd, remaining, err := root.Find(args)
			if err != nil || len(remaining) != 0 {
				return commandError("command_invalid", "Unknown help topic. Run 'aimount --help' for commands.", 1)
			}
			return cmd.Help()
		},
	})
	completion := group("completion", "Generate a shell completion script")
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		cmd := &cobra.Command{Use: shell, Short: "Generate " + shell + " completion", Args: noArgs}
		cmd.RunE = func(_ *cobra.Command, _ []string) error {
			o.Command = "completion"
			switch shell {
			case "bash":
				return root.GenBashCompletionV2(&output, true)
			case "zsh":
				return root.GenZshCompletion(&output)
			case "fish":
				return root.GenFishCompletion(&output, true)
			default:
				return root.GenPowerShellCompletionWithDesc(&output)
			}
		}
		completion.AddCommand(cmd)
	}
	// Cobra's completion errors bypass SetErr and print raw arguments globally.
	// Validate once with pflag before allowing its internal repeat parsing.
	request := &cobra.Command{Use: cobra.ShellCompRequestCmd, Aliases: []string{cobra.ShellCompNoDescRequestCmd}, Hidden: true, DisableFlagParsing: true}
	root.AddCommand(request)
	selected, requestArgs, _ := root.Find(args)
	root.RemoveCommand(request)
	completing := selected == request
	if completing {
		o.Command, o.Output = "completion", "text"
		valid := validCompletion(root, requestArgs)
		o.Output = "text"
		if !valid {
			o.Help = fmt.Sprintf(":%d\n", cobra.ShellCompDirectiveError)
			return o, nil
		}
		for _, input := range inputs {
			input.replay = true
		}
	}
	_, err := root.ExecuteC()
	if jsonOutput && !completing {
		o.Output = "json"
	}
	if err != nil {
		return o, err
	}
	if output.Len() > 0 {
		o.Help = output.String()
		if completing {
			o.Output = "text" // Shell protocol, never the user's JSON result format.
		} else if o.Command != "completion" {
			o.Command = "help"
		}
		return o, nil
	}
	if o.Command == "link" && len(o.Args) > 0 {
		if inputs["project"].set {
			return o, errors.New("Specify the Project once")
		}
		o.Project = o.Args[0]
		inputs["project"].set = true
		if o.Project == "" {
			return o, errors.New("Project cannot be empty")
		}
	}
	if o.Command == "org" && len(o.Args) == 2 {
		o.Organization = o.Args[1]
		if o.Organization == "" {
			return o, errors.New("Organization cannot be empty")
		}
	}
	if o.Recover && o.Yes {
		return o, errors.New("--recover does not use --yes")
	}
	if o.RequireEmpty && o.Prune {
		return o, errors.New("--require-empty cannot be combined with --prune")
	}
	explicit := map[string]bool{}
	for name, input := range inputs {
		explicit[name] = input.set
	}
	return resolveOptions(o, explicit, env, tty)
}

func validCompletion(root *cobra.Command, args []string) bool {
	if len(args) == 0 {
		return false
	}
	cmd, remaining, err := root.Find(args[:len(args)-1])
	if err != nil {
		return false
	}
	cmd.InitDefaultHelpFlag()
	cmd.LocalFlags() // Merge inherited flags before looking up a value being completed.
	lookup := func(arg string) *pflag.Flag {
		if strings.HasPrefix(arg, "--") {
			return cmd.Flags().Lookup(strings.TrimPrefix(arg, "--"))
		}
		if arg == "-h" {
			return cmd.Flags().ShorthandLookup("h")
		}
		return nil
	}
	last := args[len(args)-1]
	if strings.HasPrefix(last, "-") {
		if name, _, equal := strings.Cut(last, "="); equal && lookup(name) == nil {
			return false
		}
	} else if len(remaining) > 0 {
		previous := remaining[len(remaining)-1]
		if strings.HasPrefix(previous, "-") && !strings.Contains(previous, "=") && previous != "--" {
			flag := lookup(previous)
			if flag == nil {
				return false
			}
			if flag.NoOptDefVal == "" {
				remaining = remaining[:len(remaining)-1]
			}
		}
	}
	return cmd.ParseFlags(remaining) == nil
}
