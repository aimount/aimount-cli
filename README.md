# Aimount App Stack CLI

Standalone Go command `aimount` for the App management API. No Bun, Node.js,
SDK checkout or API source is needed to run the binary. This is not the shipped
Cloud CLI, Runtime API or Agent API CLI.

## Build and install locally

Go 1.27.3 is the current build baseline. Linux and macOS, amd64 and arm64, are the
supported build targets; Windows is not supported. Building a target is not native
execution evidence for it.

```sh
make build
./dist/aimount help
# Optional local installation, choosing a directory already on your PATH:
install -m 0755 dist/aimount "$HOME/.local/bin/aimount"
make candidates       # Four CGO_ENABLED=0 binaries plus dist/SHA256SUMS
make test             # Unit/process/native tests, race detector and vet
```

Check the installed CLI offline with `aimount --version` or `aimount -v`.
`aimount --version --json` reports the CLI version in `result.version`; the
outer `version` is the automation protocol version. Go installs report the
embedded module version. Builds without version metadata report `dev`.

For release assets, run `make candidates VERSION=<tag>` with the intended tag
(including the `v` prefix) so builds made before tagging show the release version
rather than a Go pseudo-version. This does not publish a release or create a tag.

## Link an Assistant App

Run `aimount app list` to see accessible Apps or `aimount app list --org acme`
to narrow the list. `aimount app info` reads the linked App; an explicit
address also works without a binding. To create an App, run
`aimount auth login --app-create` and approve App creation in the browser,
then `aimount app create --org acme --name Store --slug store`. The slug is
optional. Creation also provisions Production and gives your account Full
Access to the new App. It does not link the directory. In CI supply a PAT
with `app_create` via `AIMOUNT_ACCESS_TOKEN`.

`aimount link acme/store` or `aimount link id:app_0123456789ABCDEF` verifies
the App and saves its ID and API in `.aimount/app.json`. Run `aimount status
--env staging` to verify the Environment. Omit `--env` only when the App has
one Environment, including those hidden from you. `aimount unlink` is offline.
`--app` selects another App for one invocation. To switch installations for that
call, also supply `--api-url`. `AIMOUNT_APP` alone cannot override a personal
binding. Optional team settings
`app` and `environment` in `aimount.yaml` must agree with the selected target.
Use `--project` explicitly for a qualified Project address on the older API.

## Compare and merge Environments

```sh
aimount env diff staging production
aimount env merge staging --into production --take agent/support --take tool/search
aimount env merge production --into staging --keep agent/support
```

Both Environments must belong to the same App. With no selection, merge proposes
source changes, skips Local resources and stops at unresolved conflicts, even
with `--yes`. Repeating `--take` or `--keep` selects only the named resources.
Use `access` for the whole Access configuration. Add `--include-local` to
explicitly select a Local resource. `--keep` accepts the current difference in
both directions; skipping a resource leaves its previous comparison base intact.

Review the final plan before confirming. In CI, use `--yes` plus `--allow-delete`
for deletions, `--allow-access-removal` for removed Plans or Quotas, and
`--allow-key-destination-change` to clear affected keys when a provider origin
changes. Merge never imports provider keys or webhook addresses. Configure
missing keys separately in the destination. If either side changes during
review, compare again.

## Offline Assistant Stack

Run `aimount render --dir ./aimount` for the base configuration, or add
`--env local` for one resolved Environment. The default output is YAML;
`--json` returns the same graph in `result`. Both commands below run offline
without sign-in. Credentials remain `{var: NAME}` locators.

```yaml
# aimount/aimount.yaml (optional for render)
environments:
  dev: {}
  local: {extends: dev}
generate:
  - {language: typescript, output: ../ui/aimount.generated.ts}
  - {language: go, output: ../backend/gen, package: gen}
```

Put `version: 1`, `kind`, `slug`, optional `enabled` and `spec` in
`models/<slug>.yaml`, `tools/<slug>.yaml`, `storages/<slug>.yaml` and
`agents/<slug>/agent.yaml`. Put instructions in the adjacent `instruction.md`.
Use `spec.modes` keyed by Mode slug with `name` and `model` per Mode. Set
`spec.default_mode` when several exist. `access.yaml` holds Plans and Quotas;
`app.yaml` holds Environment settings. Both are optional.

Mirror those paths under `environments/dev/` and `environments/local/`.
Mappings merge in that order, lists replace, `null` removes a field. Use
`override: replace` with a complete file or `override: remove` alone. Markdown
replaces the full instruction. The CLI validates references after merging.

`aimount generate --env local` writes `App` for `createAssistant<App>()` and
`createToolHandler<App>()`, and Go constants and Tool types in `aimount.gen.go`.
Paths are relative to the Stack, within its parent tree. Use `--check` in CI
to fail on missing or stale outputs. Generation does not overwrite handwritten
files. Types describe common JSON shapes; Cloud validates the actual schemas.
Use `aimount generate --remote --env production` to generate from a linked App
instead of the local definitions. This reads Agent and Mode names, Tool schemas,
and Plan and Quota names, including disabled resources. It requires read access
to Agents, Tools and Access. Only output settings and target constraints come
from `aimount.yaml`. Add `--check` to compare without writing files.
## Sync an Environment

```sh
aimount auth login --development
aimount link acme/store
aimount pull --env staging
aimount plan --env staging
aimount apply --env staging
```

Pull writes base files in a flat Stack. With local layers it writes differences
from the selected layer's parent and preserves the base and sibling layers. It
keeps local variable names for matching Model and Connection slugs. Review
changes before overwriting local files. Recover interrupted publication with
`aimount pull --recover`. Hosted destinations hidden by permissions are retained.
Omitting a channel keeps it; an explicit `tool_endpoint: null` or
`event_endpoint: null` requests disconnection. Provider key values are sent only
on apply for reviewed replacements. Changing provider or origin requires a
second approval (`--allow-key-destination-change` plus `--yes` in CI).

## Develop in your Personal Environment

```yaml
# aimount/aimount.yaml
dev:
  forward_to: http://localhost:8080/tools
  events_to: http://localhost:8080/events
  env_file: ../.env.local
```

Run `aimount dev` from a linked directory. It selects only your own Personal
and builds the `local` layer when present. On first creation, review the Stack
and supply or skip missing provider keys. Without local resources, choose a
snapshot or an empty Personal. Snapshots copy configuration without secrets or
user data. The CLI offers to add missing Assistant credentials to the dotenv
file. Keep this file private and out of version control.

Both local handlers are optional. Override them with `--forward-to` and
`--events-to`. Use an explicit port on `localhost`, `127.0.0.1` or `[::1]`.
The CLI skips hosted webhook URLs, keeps the Event filter and forwards signed
bytes; verify signatures in your backend. With a Development PAT, open the
displayed link and approve the connection for up to eight hours. Replacing
another CLI requires explicit confirmation. `--no-watch` skips file watching
but keeps configured handlers connected. Otherwise local edits sync after
initial approval; review any Console conflict before restarting. Ctrl+C
disconnects without deleting the Environment or revoking backend credentials.

## Commands

Normal workflow (API selection and login are separate):

```sh
mkdir aimount-stack
cd aimount-stack
aimount auth login
aimount link                    # Bind the API URL and Project ID to this directory
aimount pull                    # Download complete configuration
# Edit models/, tools/, agents/, apps/
aimount plan
aimount apply                   # Review and confirm; there is no push command
aimount pull --yes              # Replace local edits with current saved state
```

`--dir` (`-d`) selects a Stack directory. Otherwise commands use `./aimount/`
when present, then the current directory; they never search parents. `.aimount/`
contains the local binding and recovery journal. `link` does not download files.

```sh
aimount                     # Root help; no login required
aimount auth                # Authentication subcommands
aimount auth login --help   # Command-specific flags and examples
aimount auth login --api-url https://api.aimount.io
aimount status --json
aimount auth logout
aimount org list
aimount project list
aimount project list --org acme
aimount project create --name "My Store" --slug my_store --org acme
aimount link acme/store --dir ./stack
aimount unlink --dir ./stack
aimount status --dir ./stack
aimount status --project id:prj_0000000000000001 --json
aimount app info paperdesk --dir ./stack
aimount plan --dir ./stack
aimount apply --dir ./stack --require-empty  # First apply to an empty Project
aimount apply --dir ./stack --prune --yes
aimount pull --dir ./stack --yes
aimount pull --dir ./stack --recover # Offline recovery only, not a new download
aimount completion zsh      # Generate an offline shell completion script
```

Commands and flags use Cobra. `help [command]`, `-h` and `--help` work at every
level without reading credentials/configuration or contacting the API, even when
target environment values are invalid. Bare `auth`, `project`, `org` and `app` show
their subcommands. Completion supports bash, zsh, fish and PowerShell; generated scripts
contain no resource discovery or stored credentials. Install a generated script
using your shell's normal completion setup.

Use `--json` for one structured document without prompts. In a terminal, `--no-color`
or `NO_COLOR` disables color; `--verbose` adds safe diagnostics. `--yes` (`-y`)
confirms an operation, not recovery, pruning or missing inputs. `plan` always
previews deletions; `apply` refuses the whole update unless `--prune` authorizes
them. `--require-empty` is an optional first-provisioning guard, not a prerequisite.

### Picking a Project and API

There is no selected Organization. `auth login` only signs you in. `org list`
shows your memberships and roles. `project list` shows all accessible active
Projects grouped by Organization; `●` marks the local binding on the same API.
`project list --org acme` filters only this invocation. JSON keeps `result.items`
flat with `organization_id` and `organization.{id,slug,name}` on each Project.
Use these instead of the former top-level `result.organization_id`. The local
`saved_project` and `saved_api` do not change with the filter.

Use `aimount link acme/store` or `aimount link id:prj_0000000000000001` to
select an exact Project. **Only interactive link** can search by a bare slug:
`aimount link store` requires a choice or confirmation even for a single match.
For resource commands the order is `--project`, `AIMOUNT_PROJECT`, then the
local binding. Use a qualified pair or prefixed ID for overrides and automation.
Qualified addresses and `--org` slugs resolve through `GET /v0/resolve`, including
current aliases. The CLI checks the resolved Project by ID; it never chooses
the first matching item in a paginated list.
Invalid values never fall through. `auth`, `org` and `project` ignore
`AIMOUNT_PROJECT`. Current API access is checked on each invocation.

Unbound commands, login and account discovery use `--api-url`, then
`AIMOUNT_API_URL`, then `https://api.aimount.io`. `link` writes the normalized
`api_url` and immutable `project_id` together in `<stack>/.aimount/project.json`.
Project commands use that API even when selecting a different Project on it.
To override the installation once, pass **both** `--api-url` and `--project`.
A conflicting environment API is rejected. To change the binding, run `link`
with the intended `--api-url` and Project. A non-default API supplied only by a
binding cannot automatically receive an environment token or provider key:
confirm the destination with an explicit matching API flag or environment variable.
When a key is required, check the address in the suggested `apply --api-url`
command before using it.

**Upgrading from beta.7 or earlier:** `org switch` is removed. `config.json` is
ignored and left untouched. Before using an environment token for a private API,
set the intended API explicitly. Re-link an ID-only binding with the exact Project
and API. Keep the same `--dir` when repairing a non-default directory.
Never assume that the same ID on a different installation is the same
Project. Each normalized API has its own saved PAT. `AIMOUNT_ACCESS_TOKEN` takes
precedence over that token without fallback.

`app info <slug|id:app_…>` resolves a binding in the selected Project.
Text shows the target and App ID; JSON includes `.result.app_id`. A valid read
without a match returns `app_not_found`; authorization, API, transport,
malformed and ambiguous binding errors are not treated as misses.

Start with `aimount status`. It checks sign-in and the selected Project online,
distinguishes an override from the directory binding and looks for local Stack
definitions without parsing their contents. The Organization shown owns the selected Project. After a denied lookup by ID, use
`org list` to find an accessible Organization rather than assuming ownership.

For an existing directory, `status` suggests `link` without a Project, `plan`
when definitions are present, or `pull` when they are absent. Create a missing
directory first. Status never writes, runs the next command or calls a provider.
Use `--verbose` for technical IDs and HTTP diagnostics, and `--json` for scripts.

`plan` and `apply` show `+` additions, `~` changes, `-` deletions, operation
counts and required key sources and destinations. Use `--verbose` for full
creation details and instruction diff hunks with two context lines. Long text
reviews and lists use `less` in a terminal when available. Quit with `q` to
continue (not approve), or cancel with Ctrl+C. `--no-pager` or `AIMOUNT_PAGER=cat`
disables paging. For first-time provisioning, `apply --require-empty` checks
for existing bindings using its own plan.

API hostnames use IDNA ASCII canonicalization and numeric default-port removal,
so equivalent Unicode/ASCII hosts and zero-padded ports select the same saved PAT.
Use ordinary DNS/IDNA, dotted decimal IPv4 or bracketed IPv6. Percent-encoded
hostnames and ambiguous numeric forms such as `127.1`, `0177.0.0.1`, `0x7f.1`
and `2130706433` are rejected before transport or credential selection. Replace
these spellings manually; no auth/config migration runs automatically.

Plan/apply strictly parse the complete authored files, then let Stack API resolve
aliases, references, lifecycle and omission/prune against current state.
They do not download a preliminary export. The API checks that the Plan request,
complete Plan response and compact Apply request (including the full read-set)
each fit in 16 MiB and each read-set array has at most 100,000 items. On
`413 payload_too_large`, no plan is presented for approval
and nothing is applied. Reduce the size of the complete desired configuration or
reviewed changes and plan again; do not omit managed resources or preconditions to
fit the limit. Common validation errors show a structural request path and reason
code (text stderr or JSON `error.details.fields`), never supplied values.
Local JSON `diagnostics` include a stable `code` (for example `invalid_syntax`
or `invalid_schema`), `category`, `file` and a human-readable `message`.

Only `apply` supplies requested provider keys, from named variables or hidden
input after review. When `apply` creates the only active App, it suggests
`aimount app connect <slug>` even if the Stack also contains archived Apps.
Next steps and recovery commands keep the API
override and explicit `--dir`. One-off hints use `org/project`; recovery and
verbose output can pin the immutable Project ID.
Commands using the directory binding need no redundant `--project`. If the path cannot be safely printed as a
shell argument, supply the original `--dir` manually. No suggestion runs a
command or carries over approval. Check the API, Project and App shown before
approving credential changes.

Device login requires a real terminal and validated HTTPS, even locally. It opens
the OS browser, prints the manual URL/code, polls serially and refuses redirects.
The standard Go TLS roots support `SSL_CERT_FILE` for a trusted local CA; never
disable certificate validation. SIGINT/SIGTERM cancellation stops local token
publication and attempts the cancellation endpoint once, for at most three
seconds. Cancellation does not revoke a PAT already issued by the server. Lost
token delivery is not retried or replaced automatically. If a token was issued
but not saved, open Personal access tokens in Aimount Cloud and revoke that token.
Use the public PAT ID in the diagnostic when available.

## Creating Projects

`aimount project create` asks for the name and suggests an editable slug when
possible. A reserved or taken slug lets you change just that field interactively. Use `--org acme` or
`--org id:org_0000000000000001` to specify the owner. Otherwise the interactive
command shows the only eligible Organization or asks you to choose among them.
Creation requires an approved token and a current Owner or Administrator role.
In automation specify `--org`, `--name` and `--slug`. Standalone creation does
not change your directory binding. The suggested `link` includes the API URL,
even on the default API, so an existing binding cannot redirect it.

`aimount link` groups Projects by owner. Type to filter by Project or Organization
name or slug; use ↑/↓ to move, Enter to select and Esc to cancel. A single Project
requires confirmation. Choose **Create Project** when offered, or accept the first
Project prompt if there are no Projects. Only successful creation can be linked.
An unknown selector never creates anything. After a lost response, retry only
the identical request at the prompt. Otherwise check `aimount project list`
before starting another creation. If only linking fails, use the returned ID
with `aimount link id:prj_0000000000000001` instead of creating another Project.

## Model provider keys

Select an App with `link` or `--app`. Address a Model in one Environment by slug
or `id:mdl_…`. Inspection needs `models:read`, testing also needs `agent_testing`
and replacing a key needs `provider_credentials`. A test with a new key needs both
permissions. These commands do not read Model YAML or apply a Stack.

```sh
aimount model info default --env staging   # Key state and dependent Runs; no provider call
aimount model test default --env staging --connection primary
aimount model replace-key default --env staging --connection primary --test
aimount model replace-key default --env staging --connection primary --from-env NEW_PROVIDER_KEY --yes --json
```

Select a Connection by slug when more than one exists. Replacement reads hidden
input unless you name a variable with `--from-env`. The source is not consent.
Both Stack and replacement require a nonblank UTF-8 key of at most 16 KiB
without line breaks or other invalid HTTP header bytes. Values are not trimmed.
`test` uses the saved key; `replace-key --test` sends the new key for a potentially
billable check before a separate write confirmation. `--yes` approves the requested
actions. `--json` never prompts. If a replacement response is lost, only the
current interactive process can offer the exact request again. Otherwise run
`aimount model info default --env staging` before taking further action. Use `model info` for
both inspection and rotation monitoring; there is no separate status subcommand.

Keep earlier keys valid at the provider while `previous_runs` is positive. Zero
only describes this Connection. Check other uses before revoking a key with its
issuer; Aimount does not revoke it for you.

## Device permissions

Run `aimount auth login` in a terminal. Check the code and account in the browser
before approving access. A new login requests Development access: App creation
and editing, full resource management, provider and App API keys, webhook URLs
and signing secrets, Agent testing, analytics, diagnostics and Organization usage.
App API keys can grant access to user data. The API checks your current rights
for each action. Login never selects an Organization or changes your binding.
An existing valid token stays signed in. To request missing permissions, run
`aimount auth login --development`, or `aimount auth login --app-create` for
App creation alone. A new authorization replaces the token for the same account.
Denial or a concurrent change leaves the current saved authorization intact.
Replacing a local token does not revoke it on the server.

For CI, supply a restricted personal token via `AIMOUNT_ACCESS_TOKEN`. Explicit tokens
and non-interactive login only check existing permissions; neither opens a browser
nor changes the saved login. `aimount status --verbose` shows the grants. In JSON, check
`app_create`, `management.app`, `management.usage` and `management.resources` under
`.result.identity.authentication`; absence means no grant.

## App credentials

```sh
# Interactive: choose a clipboard or file, name the key and opt in to signing.
aimount app connect acme/paperdesk --env production
# CI: write only missing settings; omit --webhook-name for a text-only backend.
aimount app connect id:app_0123456789ABCDEF --env production --name "Production backend" \
  --webhook-name "Production signing" -o .env.local --yes --json
# Add an independent Event secret to the same backend without replacing the key.
aimount app connect id:app_0123456789ABCDEF --env production --channel events \
  --webhook-name "Production events" -o .env.local --yes --json

# Manual rotation: issue, switch and verify every receiver, then revoke the old ID.
mkdir -m 700 ./local-secrets  # Keep secrets and dotenv files out of version control
aimount app api-key create acme/paperdesk --env production --name "Backend v2" --out ./local-secrets/key
# Optional: issue a separate key allowed to Reset or Grant User Quotas.
aimount app api-key create acme/paperdesk --env production --name "Support" --quotas-write -o ./local-secrets/support
aimount app webhook-secret create acme/paperdesk --env production --channel tools --name "Signing v2" -o ./local-secrets/signing
aimount app api-key list acme/paperdesk --env production --json
aimount app webhook-secret list acme/paperdesk --env production --channel events --json
aimount app api-key revoke acme/paperdesk 0000000000000001 --env production --yes
aimount app webhook-secret revoke acme/paperdesk id:0000000000000002 --env production --channel tools --yes
```

Specify `org/app` or `id:app_…` and select the target with `--env` when ambiguous.
`--channel` defaults to `tools`; `events` uses its own inventory and signatures. Names are
case-sensitive labels, not selectors: 1–256 Unicode code points, without control
characters or leading/trailing whitespace. A name is unique within its Environment and
kind until explicit revocation; an expired key still holds its name. Up to two
webhook secrets can overlap; each request carries signatures for both. Revoke
by ID or choose interactively from the unrevoked inventory; review and confirm
unless using `--yes`. No command revokes an old credential automatically.

Without prompts (including `--json` and `CI=true`), supply `--out` and a name for
each new credential. Otherwise the CLI can prompt for names and offer the local
clipboard (macOS `pbcopy`, Linux `wl-copy` or `xclip` in `/usr/bin`) or a file.
Clipboard managers may keep copies. The CLI never reads the clipboard or prints
the value. Use a user-owned directory without group/other write permissions.
`create` saves the raw value with no newline to a new `0600` file, never replacing
an existing entry. JSON create/revoke results include `.result.id` and
`.result.app_id`; list exposes `.result.items` and `.result.app_id`.

App API keys use `app_credentials`; signing secrets use `webhook_secrets`.
Add `--quotas-write` to `app api-key create` or `app connect` to allow Reset and
Grant. This requires `quota_adjustments` and sends `permissions.quotas: write` only when issuing
a new key. The default grants no adjustment authority. `connect` never upgrades
an existing key. Create and list show granted `scopes`; `connect` reports them
as `api_key_scopes` for a newly issued key. Key privileges are outside Stack.

Only `connect` may atomically extend an explicitly chosen dotenv file. The file
summary shows the absolute destination before approval and distinguishes a
matching Environment ID, fields already set and missing settings.
It checks the API, Environment and existing key ID against the inventory, without
sending that key. It plans `AIMOUNT_API_URL`, `AIMOUNT_ASSISTANT_ENVIRONMENT_ID`,
`AIMOUNT_ASSISTANT_API_KEY` and optionally `AIMOUNT_ASSISTANT_TOOL_SECRET` or
`AIMOUNT_ASSISTANT_EVENT_SECRET`;
confirm the additions or pass `--yes`. The destination is relative to the process
working directory, not `--dir`. A simple UTF-8 dotenv file (up to 1 MiB) may have
comments, optional `export` and single-line literal assignments. Duplicates,
ambiguous syntax, unsafe paths and inconsistent App identity stop before issuance.
No automatic dotenv loading, secret testing, overwrite of filled values, or
rotation. A complete file needs no changes. Both `create` and `connect` lock
the destination directory before issuance. Run file deliveries to the same
directory sequentially. `connect` rechecks the original before rename; avoid
concurrent edits because other programs need not honor the lock.

If webhook setup fails after key creation, `connect` still delivers the API, Environment ID
and key and exits with an error. Reuse the same file to add only missing settings.
`credential_create_unknown` means issuance could not be confirmed: list and
reconcile IDs before another attempt. `credential_name_conflict` (HTTP 409) gives
an existing `.error.details.credential_id`; this does not prove which attempt
created the record or recover the value. `credential_file_unconfirmed` reports
confirmed issuance with uncertain delivery. Check the reported IDs and destination;
in a terminal you can choose a second destination for the same in-memory value.
A killed process may leave a private `.aimount-credential-*` temporary file;
treat it as secret material and remove it after reconciliation. No automatic
issuance retry or recovery receipt is stored.

## Authored files

```text
models/*.yaml
tools/*/tool.yaml
tools/*/contracts/*.yaml
agents/*/agent.yaml
agents/*/instruction.md
apps/*.yaml
```

Model, Tool, Agent and App YAML envelopes contain `version: 1`, lowercase
`kind`, `slug`, optional `archived`, and `spec`. The slug identifies the resource
in URL or YAML references; `spec.name` is its human-readable name. Agents have an
optional `description`, and refer to Tools by slug or `{slug, contract}`.
Nested `tool_contract` envelopes still use `name`, which Tool `current_contract`
selects. Model Connections use `slug` and `name`. Models and Agents belong to a Project. Apps bind them using lists of objects.
Each `model` or `agent` references its Project slug. The local name defaults to that
slug; use `as` to choose another. Local names are unique within each list (up to 100).
`pull` emits `as` only when the local name differs from the current Project slug.
A Project Agent can appear more than once with different settings. Plan names
and their local Agent rules remain mappings.

```yaml
version: 1
kind: app
slug: paperdesk
spec:
  name: Paperdesk Assistant
  max_concurrent_runs: 3         # optional App ceiling, no reserved slots
  models:
    - model: economy_model
      as: fast
      pricing: {input: 1, cached_input: 0, output: 4}
    - model: reasoning_model
      as: smart
      pricing: {multiplier: 1.5}
      effort: {allowed: [low, medium, high]}
  default_model: fast            # required with two or more Models
  agents:
    - agent: form_assistant
      as: form
      max_steps: 10              # optional, 1–100 on Free/Pro; omitted means 20
      models:                    # explicit set; does not follow later additions
        - fast
      storages:
        - document_templates
    - agent: main_assistant
      as: main      # omitted models inherit every App Model
      storages:
        - product_documentation
      memory: read_write         # none (default), read or read_write
  quotas:
    forms: {agents: [form], metric: requests, period: 1m}
    weekly: {name: Weekly allowance, metric: price_usd, period: 7d, visible: true}
  default_plan: free             # required with two or more Plans
  plans:
    free:
      agents:
        main:
          input: false
      limits: {forms: 10, weekly: 0}
    plus:
      name: Plus
      limits: {weekly: '12.50'}
      models:
        smart: {effort: {default: high}}
      agents:
        main:
          default_model: fast
          tools:
            allowed:             # empty list denies every Tool
              - documents_read
          memory: read           # narrows the local Agent ceiling
  tool_endpoint:
    url: https://tools.paperdesk.example/aimount   # or var: VARIABLE
```

Local validation checks structure, key grammar, unique sets, bounds, that every
local key reference names a key of the same App, and effective defaults.
A local Agent default is its explicit `default_model` (inside its `models`), else
`spec.default_model` when in its set, else its sole Model. A Plan `models.allowed`
narrows that set; a Plan `default_model` must be in the local Agent's Models and,
unless `input: false`, in `models.allowed`. Excluding the inherited default needs
an explicit Plan `default_model` unless `input: false`; there is no sole-key
fallback at Plan level. Local Agent `memory` (`none`, `read` or `read_write`;
omitted means `none`) is its User Memory ceiling, and a Plan `memory` only narrows
it; see `app/reference/memory.md` in the docs repository. The API decides Project
references, lifecycle and Plan
Tool membership in the complete resulting graph. Plans have no `archived` field and
the file carries no Users, assignments, Memory records or runtime data. Pull sorts
dictionaries and sets, and keeps omitted local Agent `models`/`default_model`
omitted, since only omission inherits later App Models. Only fixed-depth `.yaml` files
participate; `.yml` and deeper examples remain unmanaged. An empty App
uses `models: []` and `agents: []`.

### Quotas, prices and reasoning effort

Define up to 100 Quotas under App `spec.quotas`. Plans and Quotas take optional
`name` labels, not `display_name`. Use their keys for references. Replace inline
lists of request rules with `plans.<key>.limits` maps as above. Omit `agents` to
include all current and future Local Agents, or supply a fixed nonempty list.
Each User shares usage across Plans and Sessions. The period (`s`, `m`, `h`, `d`,
up to 30 days) starts at first use. A missing threshold tracks usage without a
ceiling, including when there are no Plans. Zero gives no base allowance.
Only `visible: true` exposes a balance to the User. Organization billing is separate.

`requests` counts accepted Inputs exactly and only supports `hard`. `cost_usd`
tracks provider cost and defaults to `hard`; `price_usd` tracks the User price
and defaults to `soft`. Hard monetary enforcement reduces the output cap to fit
an estimate with a margin. Soft requires a positive balance for paid calls but
does not shorten output. Actual spend can exceed either monetary limit.
`aimount plan` and the apply preview warn before removing a Quota or changing
its key, metric or effective duration. Usage and Grants do not transfer. A label
or threshold edit, or changing `24h` to `1d`, keeps the existing period.

Example fields for the `reasoning_model` Project Model `spec`:

```yaml
limits: {context_window_tokens: 200000, max_output_tokens: 16384, min_output_tokens: 1024}
cost: {input: 3, cached_input: 0.30, cache_write: 3.75, output: 15}
effort: {allowed: [low, medium, high, xhigh], default: medium}
```

Rates are USD per million tokens. A Connection's `cost` replaces the whole
Model card. Each card needs `input` and `output`; cache rates default to input,
`reasoning` to output. Local Model `pricing` is a full card, a `multiplier` of
cost, or omitted to use cost. Monetary Quotas need rates on **every** eligible
route, including fallback. The API checks route coverage and effort inheritance
across the complete graph during plan and apply. `missing_quota_cost` points to
the Connection by index; `invalid_effort` identifies the App models or plans
collection whose override conflicts with its parent. Independent price-only tracking needs no provider
cost. Use plain decimals or quoted digits (up to six fractional digits, 32
characters, no exponents or signs). The CLI sends exact strings for USD limits,
rates and multipliers, and integers for requests and tokens. `min_output_tokens`
is the minimum affordable capacity, not a required response length; it defaults
to the smaller of 1024 and `max_output_tokens`.

Declare only native effort levels supported by every Connection: `none`,
`minimal`, `low`, `medium`, `high`, `xhigh`, `max`. The Model needs a default
unless its list has one entry. Omit `effort` to delegate to the provider and
disable downstream settings. `none` is explicit. Connection-level effort and
combining effort with `thinking: disabled` are invalid. The App offers just the
Model default unless `allowed` exposes a subset. Plans inherit or narrow that
offer. A `default` never expands a list; choose one explicitly if several levels
remain and the inherited default is excluded. A singleton fixes the level.

### Webhooks and Connections

Optional `tool_endpoint` receives every `server_webhook` Tool call of the
App's local Agents; the receiver routes by `tool.id` or `tool.invocation_name`. Use
exactly one of `url: https://...` (no credentials, query or fragment) or
`var: VARIABLE`. An exported URL updates the endpoint. If unset, a saved
address is retained; otherwise interactive apply shows the initial plan, then asks
once per missing variable. Press Enter to skip. If you enter a URL, review the
updated plan before confirming. An explicitly empty variable is invalid. If either side
is env-backed, Plan keeps both sources and flags an effective address change in
text and JSON without showing either address. Generated variable names skip retained names using `_2`, `_3`, and so on.
Pull never writes an env-backed
URL: it keeps a matching local `var`, otherwise it writes `AIMOUNT_APP_<length>_<NAME>_13_TOOL_ENDPOINT_URL`
(for `paperdesk`: `AIMOUNT_APP_9_PAPERDESK_13_TOOL_ENDPOINT_URL`).
Webhook signing secrets never appear in Stack files, plans or pull output.
Use `app webhook-secret` or `app connect` separately.

Plan output shows changed fields, keys and set differences rather than list
positions, plus the effective Model set of local Agents that inherit
`spec.models`. Local Agent changes apply to queued inputs when their Run starts;
removing a key or Plan keeps Sessions, history and accounting, while tokens and
queued inputs bound to a removed Plan are refused.

Model Connections with `provider: openai_compatible` and `api: chat_completions` may set
`thinking: disabled` or `output_token_parameter: max_tokens`, independently.
Other providers/APIs reject both fields. Omission keeps the provider's thinking
default and uses `max_completion_tokens` for compatible Chat Completions. Pull
preserves explicit values without writing defaults; plan shows edits to either.
Model credentials use `{api_key: {var: VARIABLE}}` or `{none: {}}`.
A `server_webhook` Contract's optional `webhook` holds only `timeout_seconds`
(1..30, default 10) and `invocation_name`; it has no URL, auth or token.
Removing an explicit invocation name restores the current Tool slug.
`plan` sends no provider keys. Only when the API requests a new key does `apply`
use the named environment variable or ask for hidden input after confirmation.
Use one variable only for the same provider and origin. An active key is retained
even when the environment changes. Replace a revoked key explicitly; ordinary
`apply` cannot restore it. CI must supply all required variables. Keys never enter
pull output or diagnostics. Do not apply an untrusted Stack with access to secrets.

Unknown/duplicate fields, anchors, aliases, tags, unsupported schemas, missing
instructions, orphan owned files and empty roots fail. Integer fields reject
genuine fractions before conversion; schema numeric tokens remain exact.
`project.yaml` is unsupported for plan/apply and preserved by pull. All discovered
resources are authoritative: omitted saved parents need explicit irreversible
`--prune`, independent of approval. Rename resources in Aimount Cloud or through the API;
existing aliases are resolved through fresh server bindings. Editing a `slug` in
YAML does not rename a resource. Pull writes current primary slugs.
App omission requires `--prune` and authorizes erasure of its Users,
conversations, files and configuration. Agent prune erases only its configuration,
preserving ordinary App history. Removing a local Agent key needs no
prune; it does not erase conversations. Physical cleanup remains asynchronous.

Stack requests and export require an explicit `apps` array, even when
empty, alongside `models`, `tools` and `agents`. Apps also participate in
the complete identity bindings and resource ETag read-set; App API keys, Users
and Sessions never enter Stack configuration. Storages are referenced by slug,
not managed or pruned by Stack. Reviewed bindings preserve the stable `sto_` ID,
even for unused Storages; replacing a Storage under its slug requires a new plan.
Active Apps can only reference active Storages. Changing a referenced
Storage's lifecycle after review requires a new plan. Use matching API and CLI
versions so Apply can send the full reviewed read-set.
Older incomplete Stack graphs are
not partial-management inputs for this CLI/API contract. The former address
`name` and `spec.display_name` fields are not accepted for the managed resources:
use matching API and CLI versions. `pull --yes` refuses to replace managed
resource YAML with either old field. Manually rename root `name` to `slug` and
`spec.display_name` to `spec.name` where present, keep `var` locators
unchanged, then retry.

Tool Schema `pattern` and every `patternProperties` key use the Go standard
library [`regexp` syntax](https://pkg.go.dev/regexp/syntax), not ECMAScript.
Supported pattern text stays unchanged; lookahead, lookbehind, backreferences
and malformed expressions fail with a file-bound safe explanation that never
prints the expression. This is an intentional authored-format change from the
TypeScript CLI: repair affected patterns manually before plan/apply or pull.
An exported unsupported pattern makes pull fail during staging validation,
leaving the original root intact. Go-only syntax is locally supported, not a
promise that another server accepts it. No translation, dropped constraints or
compatibility engine is provided.

## Local state and recovery

Versionless `auth.json` is stored in:

- macOS: `$HOME/Library/Application Support/aimount/`
- Linux: `${XDG_CONFIG_HOME:-$HOME/.config}/aimount/`

JSON publication is atomic; files are mode `0600`. Logout revokes the selected
API's saved CLI session and removes that entry. A missing entry is a no-op.
It never sends `AIMOUNT_ACCESS_TOKEN` for logout. If revocation cannot be
confirmed, the CLI removes the local entry and reports an error; check the
token in Aimount Cloud. Login/logout read fresh
auth state under a short nonblocking native descriptor flock after network waits.
The mode-0600 `auth.json.lock` inode persists; never unlink it during use. Lock
contention exits 2 and requires explicit retry. Link only writes the binding and
its `.gitignore` entry; unlink only removes a valid binding. Both commands
refuse symlinks in `.aimount/project.json`. An unsafe `.gitignore` is left
untouched with a warning. Repeating unlink returns `unlinked: false`.

Pull keeps the Stack root directory in place, including when invoked inside it.
The persistent mode-0600 `.aimount/pull.lock` serializes pull and plan/apply across
their complete resource-file use. Each managed file is published by atomic rename;
the complete tree is not an atomic snapshot for external readers. Unmanaged files,
binding, relative symlinks and matching environment locators stay in place. Managed
symlink ancestors are refused; staging validation and detected managed-file edits abort
before publication. Ordinary write errors attempt rollback.

Change detection covers managed contents, permissions and fixed-depth discovery
membership only. Edits to unrelated files do not abort pull; those files are never
read or replaced for publication. The validated `next/` tree and backups share one
prepared journal directory, activated only after validation and conflict checks.

Different managed paths that resolve to the same physical file (case-only aliases
on macOS or hard links) are refused before publication. Rename such files to an
unambiguous temporary spelling before pulling; CLI does not guess a case-only
rename or weaken recovery conflict checks. Resource identity still comes from the
authored slug, not its filename.

An interrupted publication leaves `.aimount/pull` with before-state backups and a
journal. Interactive pull and apply ask separately before recovery, even with `--yes`.
`plan` and non-interactive commands refuse that state. Run `aimount pull --recover`
in the same root to restore pre-pull files, or finalize already committed cleanup;
it runs offline without credentials and never starts a new download. Recovery
refuses unknown content or permission changes after interruption rather than overwriting them: keep backups
and inspect the conflict. Never delete the journal to bypass this guard. Temporary
`.aimount/.pull-prepare-*`/`.pull-cleanup-*` leftovers are not active
journals; inspect before manual removal. Arbitrary editors do not join CLI locks.

JSON mode emits one version-1 automation envelope and never prompts. Exits:
success `0`; validation/auth/network `1`; concurrency `2`;
confirmation/cancellation `3`. `CI=true`, a nonterminal stdin, JSON mode or
`--non-interactive` disable prompts.

Text mode shows context summaries, a Project table, managed file names and apply
results. Errors/warnings are plain text on stderr, not JSON string literals;
unsafe terminal control characters in data are escaped. Explicit `--json`
keeps the machine contract, including help/completion as success-envelope strings.
The shell-internal `__complete` protocol stays raw regardless of `--json`; this
exception is for generated completion scripts, not ordinary command automation.

Use `apply --require-empty` for first provisioning. It refuses plans with any
existing resource or binding (`stack_not_empty`, exit 2), and an empty plan is
not a successful provisioning. It cannot be combined with `--prune`. Apply
still sends the reviewed read set, so a concurrent Stack change can invalidate
it. In interactive text mode the plan and prompt go to stderr. The receipt summarizes confirmed changes on stdout. Use `--verbose` for per-resource
IDs or `--json` for structured results.

Apply retains one route/body/read-set/server-Date-derived `s1` key in process
memory. Unknown outcomes, including an Apply request timeout, offer only explicit
identical retry after Retry-After interactively; there is no automatic resend,
replan, rekey or receipt journal.
Leaving loses this memory and does not cancel or roll back server effects.
Noninteractive unknown outcomes fail without another mutation.

API-owned real PostgreSQL/HTTP tests use `AIMOUNT_TEST_APP_CLI` as the absolute
built executable (`TestStackCLIRealBackend`, `TestDeviceRFCClientBackendFlow`).
CLI process tests accept the same variable to qualify a prebuilt candidate without
a Go compiler; without it they build the local source. For example:

```sh
AIMOUNT_TEST_APP_CLI="$PWD/dist/aimount-darwin-arm64" go test ./cmd/aimount -count=1
```

CLI fixtures do not prove server authority, transaction atomicity or single
issuance. See [ARCHITECTURE.md](ARCHITECTURE.md), [TESTS.md](TESTS.md) and
[REVIEW.md](REVIEW.md) for owning standards.

## Dependencies and license

MIT, copyright 2026 Aimount; see [LICENSE](LICENSE). Maintained YAML Node parsing
uses `go.yaml.in/yaml/v3` (MIT/Apache-2.0); JSON Schema grammar uses
`github.com/santhosh-tekuri/jsonschema/v6` (Apache-2.0), and native OS calls use
`golang.org/x/sys` (BSD-3-Clause). API hostname canonicalization uses
`golang.org/x/net/idna` (BSD-3-Clause), rather than a custom Punycode implementation.
Schema compilation uses a detached numeric
grammar projection, never replacing original data tokens. Dependencies are
pinned in `go.mod`/`go.sum`. Cobra (Apache-2.0) and pflag (BSD-3-Clause) own the
command/help/flag shell; no Viper, generator or API module is imported.
