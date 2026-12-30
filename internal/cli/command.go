package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// A string option is explicit input: empty and repeated values are not defaults.
type stringOption struct {
	target *string
	set    bool
}

func (v *stringOption) String() string { return *v.target }
func (v *stringOption) Type() string   { return "string" }
func (v *stringOption) Set(value string) error {
	if v.set || value == "" || strings.HasPrefix(value, "--") {
		return errors.New("provide one nonempty value")
	}
	v.set = true
	*v.target = value
	return nil
}

func parseOptions(args []string, env map[string]string, tty bool) (Options, error) {
	o := Options{Output: "text"}
	var output bytes.Buffer
	root := &cobra.Command{
		Use: "aimount", Short: "Manage Aimount App resources as a declarative Stack",
		Long:          "Manage one App Environment per Stack.\nUse pull to export configuration, plan to review changes, and apply to save them.",
		Example:       "  aimount auth login\n  aimount link acme/store --dir ./stack\n  aimount pull --dir ./stack --env staging\n  aimount plan --dir ./stack --env staging",
		SilenceErrors: true, SilenceUsage: true,
		SuggestionsMinimumDistance: 2,
		CompletionOptions:          cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.SetOut(&output)
	root.SetErr(io.Discard)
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
	} {
		input := &stringOption{target: f.target}
		inputs[f.name] = input
		flags.Var(input, f.name, f.usage)
	}
	flags.BoolVar(&o.NonInteractive, "non-interactive", false, "Never prompt; fail when confirmation is required")
	inputs["dir"] = &stringOption{target: &o.Root}
	flags.VarP(inputs["dir"], "dir", "d", "Stack directory (default: ./aimount if present, otherwise .)")
	flags.BoolVar(&o.NoPager, "no-pager", false, "Print directly without a pager")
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
	version := root.Flags().BoolP("version", "v", false, "Print the installed Aimount CLI version")
	root.Args = noArgs
	root.RunE = func(cmd *cobra.Command, _ []string) error {
		if *version {
			o.Command = "version"
			return nil
		}
		return cmd.Help()
	}
	auth := group("auth", "Sign in and manage local App authorization")
	login := leaf(auth, "login", "Approve CLI permissions in your browser", "  aimount auth login\n  aimount auth login --app-create")
	login.Flags().BoolVar(&o.AppCreate, "app-create", false, "Request App creation only when a new login is needed")
	login.Flags().BoolVar(&o.Development, "development", false, "Request Development access if the saved token lacks it")
	login.MarkFlagsMutuallyExclusive("development", "app-create")
	leaf(auth, "logout", "Revoke and remove the saved CLI session for the selected API", "")
	leaf(auth, "revoke-current", "Revoke the token supplied in AIMOUNT_ACCESS_TOKEN", "")
	operation := group("operation", "Observe an approval initiated with your personal token")
	for _, action := range []string{"status", "wait"} {
		cmd := leaf(operation, action, map[string]string{"status": "Read the current outcome once", "wait": "Wait for an outcome without resubmitting the operation"}[action], "")
		cmd.Use = action + " <mop_…>"
		cmd.Args = func(_ *cobra.Command, args []string) error {
			if len(args) != 1 || !idValid(args[0], "mop") {
				return errors.New("provide a management operation ID")
			}
			return nil
		}
	}
	automation := group("automation-token", "Manage CI tokens for one Environment with a personal token")
	automation.PersistentFlags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	automation.PersistentFlags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	for _, action := range []string{"list", "create", "edit", "rotate", "revoke"} {
		cmd := leaf(automation, action, action+" Environment automation credentials", "")
		if action != "list" && action != "create" {
			cmd.Use = action + " <aut_…>"
			cmd.Args = func(_ *cobra.Command, args []string) error {
				if len(args) != 1 || !idValid(args[0], "aut") {
					return errors.New("provide an Automation Token ID")
				}
				return nil
			}
		}
		if action == "create" || action == "edit" {
			cmd.Flags().Var(&stringOption{target: &o.CredentialName}, "name", "Token name")
			cmd.Flags().Var(&stringOption{target: &o.TokenPolicy}, "policy", "JSON file with resources and optional document_storage_ids (default on create: Deployment)")
		}
		if action == "create" || action == "rotate" {
			cmd.Flags().Var(&stringOption{target: &o.SecretFile}, "out", "New private file for the one-time token")
		}
		if action == "rotate" {
			cmd.Flags().Var(&stringOption{target: &o.Overlap}, "overlap", "Previous secret lifetime: none (default), 1h, 24h or 7d")
		}
		if action != "list" && action != "revoke" {
			cmd.Flags().Var(&stringOption{target: &o.TokenExpiry}, "expires", "Expiry as RFC 3339 or never")
		}
	}
	org := group("org", "View accessible Organizations")
	leaf(org, "list", "List Organizations and roles", "")
	inputs["org"] = &stringOption{target: &o.Organization}
	inputs["name"] = &stringOption{target: &o.AppName}
	inputs["slug"] = &stringOption{target: &o.AppSlug}
	link := leaf(root, "link", "Bind a directory to an App", "  aimount link acme/store -d ./stack")
	link.Use = "link [org/app | id:app_…]"
	link.Long = "Bind this Stack directory to an App and its API."
	link.Args = cobra.MaximumNArgs(1)
	link.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	leaf(root, "unlink", "Remove the local directory binding", "")
	status := leaf(root, "status", "Check sign-in, App and Environment", "  aimount status --env staging")
	status.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	status.Flags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	dev := leaf(root, "dev", "Set up your Personal Environment for local development", "  aimount dev --app acme/store --no-watch")
	dev.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	dev.Flags().Var(&stringOption{target: &o.ForwardTo}, "forward-to", "Local HTTP(S) Tool receiver with explicit port")
	dev.Flags().Var(&stringOption{target: &o.EventsTo}, "events-to", "Local HTTP(S) Event receiver with explicit port")
	dev.Flags().BoolVar(&o.NoWatch, "no-watch", false, "Disable Stack file watching")
	envs := group("env", "Compare and merge Environment configuration")
	diff := leaf(envs, "diff", "Compare source and target Environments", "  aimount env diff staging production")
	diff.Use = "diff <source> <target>"
	merge := leaf(envs, "merge", "Review and merge selected resources into another Environment", "  aimount env merge staging --into production --take agent/support --keep tool/search")
	merge.Use = "merge <source> --into <target>"
	merge.Flags().Var(&stringOption{target: &o.Layer}, "into", "Target Environment slug or id:env_…")
	merge.Flags().StringArrayVar(&o.Take, "take", nil, "Take source configuration for kind/slug or access (repeatable)")
	merge.Flags().StringArrayVar(&o.Keep, "keep", nil, "Accept current target for a conflict (repeatable)")
	merge.Flags().BoolVar(&o.IncludeLocal, "include-local", false, "Include explicitly selected Local resources")
	merge.Flags().BoolVar(&o.AllowDelete, "allow-delete", false, "Approve reviewed resource deletions")
	merge.Flags().BoolVar(&o.AllowKeyDestinationChange, "allow-key-destination-change", false, "Approve clearing keys for changed provider origins")
	merge.Flags().BoolVar(&o.AllowAccessRemoval, "allow-access-removal", false, "Approve reviewed Plan or Quota removals")
	for _, cmd := range []*cobra.Command{diff, merge} {
		cmd.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
		cmd.Args = func(c *cobra.Command, args []string) error {
			if c == diff && len(args) == 2 {
				o.Layer = args[1]
			}
			if (c == diff && len(args) != 2) || (c == merge && len(args) != 1) || !validSelector(args[0], "env") || !validSelector(o.Layer, "env") || args[0] == o.Layer {
				return commandError("command_invalid", "Provide different source and target Environments", 1)
			}
			return nil
		}
	}
	storage := group("storage", "Manage Knowledge documents in one Environment")
	storage.PersistentFlags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	storage.PersistentFlags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	for _, action := range []struct {
		use, help string
		min, max  int
	}{
		{"list", "List Storages", 0, 0}, {"info <slug> [path]", "Inspect a Storage or Document", 1, 2},
		{"ls <slug> [folder]", "List immediate children of a folder", 1, 2}, {"download <slug> <path>", "Save a verified original to a new file", 2, 2},
		{"search <slug> <query>", "Search published documents", 2, 2},
		{"sync <slug> <dir>", "Compare and upload a local tree", 2, 2},
		{"upload <slug> <file>", "Upload one Document", 2, 2},
		{"mv <slug> <from> <to>", "Move a Document without replacing another", 3, 3},
		{"rm <slug> <path>", "Delete one Document", 2, 2},
		{"delete <slug>", "Delete a Storage and its Documents", 1, 1},
	} {
		name, _, _ := strings.Cut(action.use, " ")
		cmd := leaf(storage, name, action.help, "")
		cmd.Use = action.use
		cmd.Args = func(_ *cobra.Command, args []string) error {
			if len(args) < action.min || len(args) > action.max || len(args) > 0 && !nameRE.MatchString(args[0]) || len(args) > 1 && args[1] == "" {
				return commandError("command_invalid", "Usage: aimount storage "+action.use, 1)
			}
			return nil
		}
		switch name {
		case "download":
			cmd.Flags().Var(&stringOption{target: &o.DownloadTo}, "out", "New local file (default: basename of the Document path)")
		case "sync":
			cmd.Flags().Var(&stringOption{target: &o.Folder}, "prefix", "Restrict changes to this remote folder")
			cmd.Flags().BoolVar(&o.DryRun, "dry-run", false, "Print the plan without writing")
			cmd.Flags().BoolVar(&o.Prune, "prune", false, "Delete reviewed remote-only Documents after successful transfers")
		case "upload":
			cmd.Flags().Var(&stringOption{target: &o.DocumentPath}, "path", "Relative path in the Storage (default: filename)")
			cmd.Flags().BoolVar(&o.Overwrite, "overwrite", false, "Allow a new version of an existing Document")
		}
	}
	agent := group("agent", "Check saved Agents as your own operator User")
	agent.PersistentFlags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	agent.PersistentFlags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	check := leaf(agent, "test", "Send a real request and wait for its result", `  aimount agent test support --env staging --text "What can you do?"`)
	check.Use = "test <slug>"
	check.Flags().Var(&stringOption{target: &o.CheckText}, "text", "Check message; real Tools and webhooks may run")
	check.Flags().Var(&stringOption{target: &o.CheckMode}, "mode", "Eligible Mode slug (default: saved default)")
	check.Flags().Var(&stringOption{target: &o.CheckSession}, "session", "Continue one of your check Sessions")
	check.Flags().Var(&stringOption{target: &o.RecoverKey}, "recover-key", "Look up an uncertain request using its original Input; never send a new one")
	check.Args = func(_ *cobra.Command, args []string) error {
		if len(args) != 1 || !nameRE.MatchString(args[0]) || strings.TrimSpace(o.CheckText) == "" || o.CheckMode != "" && !nameRE.MatchString(o.CheckMode) || o.CheckSession != "" && !idValid(o.CheckSession, "ses") || o.RecoverKey != "" && !checkKey.MatchString(o.RecoverKey) {
			return errors.New("Provide an Agent slug, --text and valid optional Mode, Session or recovery key")
		}
		return nil
	}
	for _, action := range []string{"status", "stop"} {
		sub := leaf(agent, action, map[string]string{"status": "Read a check Request without sending a message", "stop": "Stop your check Session"}[action], "")
		prefix := map[string]string{"status": "req", "stop": "ses"}[action]
		sub.Use = action + " <" + prefix + "_…>"
		sub.Args = func(_ *cobra.Command, args []string) error {
			if len(args) != 1 || !idValid(args[0], prefix) {
				return errors.New("Provide a valid " + prefix + "_… ID")
			}
			return nil
		}
		if action == "stop" {
			sub.Flags().Var(&stringOption{target: &o.RecoverKey}, "recover-key", "Recover the previous Stop without cancelling new work")
		}
	}
	model := group("model", "Inspect remote Model connections and manage provider keys")
	model.PersistentFlags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	model.PersistentFlags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	catalog := leaf(model, "catalog", "List published routes and mark matching external IDs", "  aimount model catalog --match gateway/vendor/model-x")
	catalog.Flags().Var(&stringOption{target: &o.CatalogMatch}, "match", "External Model ID to match without selecting a route")
	sample := leaf(model, "sample", "Print an editable Stack Model without saving or testing it", "  aimount model sample openai/responses/model-x --custom smart")
	sample.Use = "sample <provider/api/model>"
	sample.Flags().Var(&stringOption{target: &o.CustomModel}, "custom", "Apply technical settings to a preview of this local Custom Model")
	sample.Flags().BoolVar(&o.SampleRates, "rates", false, "Copy only the named source's USD cost; gateway rates may differ")
	sample.Args = func(_ *cobra.Command, args []string) error {
		if len(args) != 1 || len(strings.SplitN(args[0], "/", 3)) != 3 || o.SampleRates && o.CustomModel == "" || o.CustomModel != "" && !nameRE.MatchString(o.CustomModel) {
			return errors.New("Choose provider/api/model from model catalog; --rates requires --custom <slug>")
		}
		return nil
	}
	for _, action := range []struct{ name, help string }{
		{"info", "Show Connections, provider key state and dependent Runs without a provider request"},
		{"test", "Send a potentially billable test using the saved connection"},
		{"probe", "Test an unsaved Stack connection with a fresh key, without applying it"},
		{"replace-key", "Replace one saved API key without applying the Stack"},
	} {
		cmd := leaf(model, action.name, action.help, "  aimount model "+action.name+" default --connection primary")
		cmd.Use = action.name + " <slug|id:mdl_…>"
		connection := &stringOption{target: &o.Connection}
		inputs[cmd.CommandPath()+"/connection"] = connection
		cmd.Flags().Var(connection, "connection", "Connection slug (required for test or replacement if multiple)")
		if action.name == "probe" {
			cmd.Use = "probe <local-model-slug>"
		}
		if action.name == "replace-key" || action.name == "probe" {
			cmd.Flags().Var(&stringOption{target: &o.FromEnv}, "from-env", "Read the new provider key from this environment variable instead of hidden terminal input")
		}
		if action.name == "replace-key" {
			cmd.Flags().BoolVar(&o.TestKey, "test", false, "Send the new key for a potentially billable test before confirming replacement")
		}
		cmd.Args = func(_ *cobra.Command, args []string) error {
			if len(args) != 1 || !validSelector(args[0], "mdl") || action.name == "probe" && !nameRE.MatchString(args[0]) || o.Connection != "" && !nameRE.MatchString(o.Connection) || o.FromEnv != "" && !envRE.MatchString(o.FromEnv) {
				return commandError("command_invalid", "Provide a Model slug or id:mdl_…, a valid connection slug and only an environment variable name for --from-env", 1)
			}
			return nil
		}
	}
	app := group("app", "Inspect an App and manage its integration")
	apps := leaf(app, "list", "List accessible Apps by Organization", "  aimount app list --org acme")
	apps.Flags().Var(inputs["org"], "org", "Organization slug or id:org_… for this call")
	createApp := leaf(app, "create", "Create an App with a Production Environment without linking the directory", `  aimount app create --org acme --name Store`)
	createApp.Flags().Var(inputs["org"], "org", "Organization slug or id:org_… for this call")
	createApp.Flags().Var(inputs["name"], "name", "App display name")
	createApp.Flags().Var(inputs["slug"], "slug", "App slug in this Organization")
	addCredentialCommands(app, &o, inputs)
	info := leaf(app, "info", "Show an App and its owner", "  aimount app info acme/store")
	info.Use = "info [org/app | id:app_…]"
	info.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	info.Args = func(_ *cobra.Command, args []string) error {
		if len(args) > 1 || len(args) == 1 && (o.App != "" || !appAddress(args[0])) {
			return commandError("command_invalid", "Provide one App as org/app or id:app_…", 1)
		}
		if len(args) == 1 {
			o.App = args[0]
		}
		return nil
	}
	plan := leaf(root, "plan", "Preview the complete Stack including deletions", "  aimount plan --env staging")
	apply := leaf(root, "apply", "Review and apply the complete Stack", "  aimount apply")
	for _, cmd := range []*cobra.Command{plan, apply} {
		cmd.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
		cmd.Flags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
	}
	apply.Flags().BoolVar(&o.AllowAccessRemoval, "allow-access-removal", false, "Separately approve removal of reviewed Plans and Quotas")
	apply.Flags().BoolVar(&o.AllowKeyDestinationChange, "allow-key-destination-change", false, "Approve sending replacement keys to changed provider origins")
	apply.Flags().BoolVar(&o.Prune, "prune", false, "Allow irreversible deletion of omitted resources and owned data")
	apply.Flags().BoolVar(&o.RequireEmpty, "require-empty", false, "Require a verified empty Environment")
	renderCmd := leaf(root, "render", "Build one Assistant Stack offline", "  aimount render --env local")
	renderCmd.Flags().Var(&stringOption{target: &o.Layer}, "env", "Local Environment configuration")
	generate := leaf(root, "generate", "Generate Assistant types from the local or saved Stack", "  aimount generate --env local --check\n  aimount generate --remote --env production")
	generate.Flags().BoolVar(&o.Remote, "remote", false, "Read the saved Environment instead of local resource files")
	generate.Flags().Var(&stringOption{target: &o.App}, "app", "Remote App address org/app or id:app_…")
	generate.Flags().Var(&stringOption{target: &o.Layer}, "env", "Local configuration or remote Environment slug or ID")
	generate.Flags().BoolVar(&o.Check, "check", false, "Fail on missing or stale types without writing them")
	pull := leaf(root, "pull", "Review and export a saved Environment into local YAML files", "  aimount pull --env staging")
	pull.Flags().Var(&stringOption{target: &o.App}, "app", "App address org/app or id:app_…")
	pull.Flags().Var(&stringOption{target: &o.Layer}, "env", "Environment slug or id:env_…")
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
	request := &cobra.Command{Use: cobra.ShellCompRequestCmd, Hidden: true, DisableFlagParsing: true}
	noDesc := &cobra.Command{Use: cobra.ShellCompNoDescRequestCmd, Hidden: true, DisableFlagParsing: true}
	root.AddCommand(request, noDesc)
	selected, requestArgs, _ := root.Find(args)
	root.RemoveCommand(request, noDesc)
	completing := selected == request || selected == noDesc
	if completing {
		o.Command = "completion"
		args = completionArgs(root, selected.Name(), requestArgs)
		if args == nil {
			o.Help = fmt.Sprintf(":%d\n", cobra.ShellCompDirectiveError)
			return o, nil
		}
	}
	root.SetArgs(append([]string{}, args...))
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
	if o.Command == "version" {
		return o, nil
	}
	if o.Command == "link" && len(o.Args) > 0 {
		if o.App != "" {
			return o, errors.New("Specify the link target once")
		}
		o.App = o.Args[0]
		if o.App == "" {
			return o, errors.New("App cannot be empty")
		}
	}
	if o.Recover && (o.App != "" || o.Layer != "") {
		return o, errors.New("offline recovery takes no remote target")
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

func completionArgs(root *cobra.Command, request string, args []string) []string {
	if len(args) == 0 {
		return nil
	}
	last := args[len(args)-1]
	cmd, remaining, err := root.Find(args[:len(args)-1])
	if err != nil {
		return nil
	}
	cmd.InitDefaultHelpFlag()
	// Keep parsed flags on the command. Replaying them would make Cobra
	// mistake the last byte of an attached value for another shorthand.
	err = cmd.ParseFlags(remaining)
	var missing *pflag.ValueRequiredError
	if err != nil {
		if !errors.As(err, &missing) || strings.HasPrefix(last, "-") || missing.GetFlag().Changed {
			return nil
		}
		last = "--" + missing.GetFlag().Name + "=" + last
	} else if name, _, equal := strings.Cut(last, "="); equal && strings.HasPrefix(name, "-") {
		if strings.HasPrefix(name, "--") {
			if cmd.Flags().Lookup(name[2:]) == nil {
				return nil
			}
		} else if len(name) != 2 || cmd.Flags().ShorthandLookup(name[1:]) == nil {
			return nil
		}
	}
	path := strings.Fields(cmd.CommandPath())
	path[0] = request
	positional := cmd.Flags().Args()
	if dash := cmd.ArgsLenAtDash(); dash >= 0 {
		positional = slices.Insert(positional, dash, "--")
	}
	return append(append(path, positional...), last)
}
