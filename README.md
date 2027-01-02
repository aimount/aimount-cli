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

Interactive `aimount link` lets you filter by Organization or App name and slug.
Only interactive link accepts a short slug such as `aimount link store`. Check
the Organization and confirm the match. If creation times out, retry only the
identical request at the prompt or inspect `aimount app list` before trying again.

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

`aimount generate --env local` writes `App` for `createAssistantAPI<App>()`, browser `createAssistant<App>()` and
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

`plan` shows omitted Agents, Models and Tools as deletions. `apply` needs
`--prune` to delete them. Storage and documents survive pruning. Omitted
`access.yaml` retains Plans and Quotas. To remove a Plan or Quota, review the
impact on users and confirm separately (in CI: `--yes --allow-access-removal`).
`apply --require-empty` needs a plan confirming an empty Environment, including
Access, integration and dictation, with the endpoint settings visible.

## Manage Knowledge documents

Select the App with `aimount link` or `--app org/app`. These commands work
without Stack files. A path is relative to one Storage in one Environment;
case matters. `ls` lists immediate children. `info` distinguishes the active
publication from a pending or failed candidate. Search uses published data.

```sh
aimount storage list --env staging
aimount storage info docs --env staging
aimount storage ls docs faq/ --env staging
aimount storage upload docs ./guide.md --path faq/guide.md --env staging
aimount storage info docs faq/guide.md --env staging
aimount storage download docs faq/guide.md --out ./copy.md --env staging
aimount storage search docs 'How do I return an order?' --env staging
aimount storage mv docs faq/guide.md faq/start.md --env staging
aimount storage rm docs faq/start.md --env staging
```

Downloads verify the bytes and create a new local file. The default name is
the last path segment. A verified candidate takes precedence over the published
original. `upload` needs `--overwrite` for any existing path, even with `--yes`.
Matching verified bytes skip transfer and indexing. A successful transfer does
not mean the candidate is published. `mv` never replaces another Document.
`storage delete docs` reviews references and the Document count before deleting
the entire Storage. This requires full Storage access, distinct from full
Document access for `rm` or pruning.

```sh
aimount storage sync docs ./faq --prefix faq/ --env staging --prune --dry-run --json
aimount storage sync docs ./faq --prefix faq/ --env staging --prune --yes --json
```

Sync compares all regular files (TXT, Markdown, PDF, DOCX, XLSX, PNG and JPEG,
up to 20 MiB each) against all pages under the prefix. Links, unsupported files
and unreadable entries stop the comparison. Omit `--prune` to keep remote-only
documents. With `--prune`, even manual uploads in that folder are eligible for
deletion after transfers succeed. An empty directory selects every Document in
scope; omitting `--prefix` selects the Storage root. Stack `apply --prune` has
no such effect. A partial failure stops subsequent writes. Inspect the paths in
`error.details.actions`, then preview again to compare verified remote state.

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

## API selection and command output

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
aimount app list --org acme
aimount link acme/store --dir ./stack
aimount status --env staging --dir ./stack
aimount app info acme/store --json
aimount plan --env staging --dir ./stack
aimount apply --env staging --dir ./stack --require-empty
aimount pull --env staging --dir ./stack --yes
aimount pull --dir ./stack --recover
aimount unlink --dir ./stack
aimount completion zsh      # Generate an offline shell completion script
```

Commands and flags use Cobra. `help [command]`, `-h` and `--help` work at every
level without reading credentials/configuration or contacting the API, even when
target environment values are invalid. Bare `auth`, `org` and `app` show
their subcommands. Completion supports bash, zsh, fish and PowerShell; generated scripts
contain no resource discovery or stored credentials. Install a generated script
using your shell's normal completion setup.

Use `--json` for one structured document without prompts. In a terminal, `--no-color`
or `NO_COLOR` disables color; `--verbose` adds safe diagnostics. `--yes` (`-y`)
confirms an operation, not recovery, pruning or missing inputs. `plan` always
previews deletions; `apply` refuses the whole update unless `--prune` authorizes
them. `--require-empty` is an optional first-provisioning guard, not a prerequisite.

Unbound commands, login and account discovery use `--api-url`, then
`AIMOUNT_API_URL`, then `https://api.aimount.io`. `link` writes the normalized
`api_url` and `app_id` together. A non-default API supplied only by the
binding cannot receive a shell token or a new provider key automatically.
Confirm the API with a matching flag or environment variable. A saved PAT
belongs to one normalized API; `AIMOUNT_ACCESS_TOKEN` takes precedence without
fallback. `org list` shows memberships; `app list` groups Apps by Organization.
`status` checks sign-in and the selected target without reading resource files.
Use `--verbose` for IDs and token permissions. Long plans and lists use `less`
when available; `--no-pager` or `AIMOUNT_PAGER=cat` disables paging.

API hostnames use IDNA ASCII canonicalization and numeric default-port removal,
so equivalent Unicode/ASCII hosts and zero-padded ports select the same saved PAT.
Use ordinary DNS/IDNA, dotted decimal IPv4 or bracketed IPv6. Percent-encoded
hostnames and ambiguous numeric forms such as `127.1`, `0177.0.0.1`, `0x7f.1`
and `2130706433` are rejected before transport or credential selection. Replace
these spellings manually; no auth/config migration runs automatically.

Plan and apply validate the assembled graph before contacting the server
planner. Neither needs a preliminary export. On `413 payload_too_large`,
reduce the size of the graph or reviewed changes and plan again. Keep the
complete intended resource set. Local JSON diagnostics include a code,
category, file and message.

Device login requires a real terminal and validated HTTPS, even locally. It opens
the OS browser, prints the manual URL/code, polls serially and refuses redirects.
The standard Go TLS roots support `SSL_CERT_FILE` for a trusted local CA; never
disable certificate validation. SIGINT/SIGTERM cancellation stops local token
publication and attempts the cancellation endpoint once, for at most three
seconds. Cancellation does not revoke a PAT already issued by the server. Lost
token delivery is not retried or replaced automatically. If a token was issued
but not saved, open Personal access tokens in Aimount Console and revoke that token.
Use the public PAT ID in the diagnostic when available.

## Test a saved Agent

Use a personal token with `agent_testing`. A check uses your own User in the
selected Environment, its Plan, Memory and quotas. It can incur real charges
and trigger Tools or webhooks. Use test destinations for isolation.

```sh
aimount agent test support --env staging --mode quick --text 'Check my order'
aimount agent status "$REQUEST_ID" --env staging --json
aimount agent stop "$SESSION_ID" --env staging --yes
```

`test` waits for the answer. Supply `--session ses_…` to continue your own
conversation. Noninteractive sends and stops require `--yes`. `--json` returns
the Request and Session IDs, status, response or failure, and authorized usage
when available. Stopping observation does not stop execution. If acceptance is
uncertain, repeat the original arguments with `--recover-key` and the reported
`r1.…` key. This only looks up the original send or Stop. It never starts work.

## Preview a Model before saving

`aimount model catalog --env staging --match gateway/vendor/model-x` lists
published routes in the selected Environment. Matches use the full external ID
first, then its last segment. Choose the exact `provider/api/model` shown, even
when more than one matches. You can pick an unrelated source or configure a
Custom route manually when there are no recommendations.

```sh
aimount model sample "$ROUTE" --env staging
aimount model sample "$ROUTE" --env staging --custom smart
aimount model sample "$ROUTE" --env staging --custom smart --rates
aimount model probe smart --env staging --connection primary --from-env NEW_PROVIDER_KEY
```

`sample` prints editable YAML to stdout. Review it before copying it into the
Stack. With `--custom`, it previews the effective local Model, keeping the slug,
Connections, key locators, cost and pricing. `--rates` instead copies only the
source's USD cost, including tiers. Your gateway may charge different rates.
Check its actual input limit, output, modalities, Tools and effort independently.
Without a recommendation, try `min(16384, max_output_tokens)` for the working
output. Save concrete values with the ordinary `plan` and `apply` workflow.

`probe` reads the local Stack and tests one unsaved Connection using a personal
token. Review the destination before confirming the potentially billable call.
For a keyed route supply a fresh key via hidden input or an explicit `--from-env`;
the CLI never selects it from the Stack locator. Permissions match a saved test
with the same key requirements below. No configuration or key is saved. The CLI
does not retry a lost response: the provider may already have processed the call.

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

For CI, supply an Environment Automation Token via `AIMOUNT_ACCESS_TOKEN`. Explicit tokens
and non-interactive login only check existing permissions; neither opens a browser
nor changes the saved login. `aimount status --verbose` shows the grants. In JSON, check
`app_create`, `management.app`, `management.usage` and `management.resources` under
`.result.identity.authentication`; absence means no grant.

## Automation Tokens

Use a personal token with `automation_tokens` and the permissions you delegate.
Choose a private destination outside the repository. The CLI creates a new file
with mode `0600`; it never includes the bearer in JSON or text output.

```sh
aimount automation-token create --app acme/paperdesk --env staging --name Deploy --out "$HOME/deploy.token"
aimount automation-token list --app acme/paperdesk --env staging --json
aimount automation-token rotate aut_0123456789ABCDEF --app acme/paperdesk --env staging --overlap 1h --out "$HOME/next.token"
aimount automation-token edit aut_0123456789ABCDEF --app acme/paperdesk --env staging --policy policy.json
aimount automation-token revoke aut_0123456789ABCDEF --app acme/paperdesk --env staging
```

Creation defaults to Deployment (full Agents, Models, Tools and Access, write
Storages) and no expiry. Supply `--expires` with an RFC 3339 timestamp or `never`.
`--policy` replaces all permissions of both secrets. For example, to publish
documents only in a selected Storage, use
`{"resources":{"documents":"write"},"document_storage_ids":["sto_0123456789ABCDEF"]}`.
Omitting the ID list covers all current and future Storages in the Environment.

In CI, inject the file value through your secret manager. Check `aimount status`
and select the same Environment for `plan`, `apply` or `storage sync`. A rotation
immediately retires the previous secret unless `--overlap 1h`, `24h` or `7d` is
selected. A second rotation retires the oldest secret immediately. If delivery
is uncertain, inspect the inventory before rotating or revoking the affected ID.
`aimount auth revoke-current --yes` revokes both secrets of the explicit
`AIMOUNT_ACCESS_TOKEN`; `auth logout` acts only on the saved login.

## Browser approvals

When a Management request returns `202` with `awaiting_approval`, open its
`approval_url` in Console as the person who issued the PAT. Review the action
within 15 minutes. With the original PAT and API URL, observe the operation:

```sh
aimount operation status mop_0123456789ABCDEF --json
aimount operation wait mop_0123456789ABCDEF
```

`status` reads once. `wait` only polls; interrupting it leaves the operation
alone. Inspect `status` before continuing automation. A successful read can
report `declined`, `expired`, `invalidated`, `failed` or `uncertain`. Neither
command submits a decision or recovers an invitation secret.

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
CLI-issued keys explicitly request full Users, Sessions and Memory, User Token issuance,
and read access to Agents and Quotas. Files, Events and transcription are not granted.
Use the Console to select a different combination, including File access.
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

For example, `models/chat.yaml` can use a custom HTTPS provider:

```yaml
version: 1
kind: model
slug: chat
spec:
  name: Chat
  type: language
  limits: {context_window_tokens: 8192, max_output_tokens: 1024, default_output_tokens: 512}
  capabilities: {input_modalities: [text], output_modalities: [text]}
  connections:
    - slug: primary
      name: Primary
      provider: custom
      base_url: https://provider.example/v1
      api: responses
      model: example
      credentials: {api_key: {var: CHAT_PROVIDER_KEY}}
```

Reference the Model in `agents/support/agent.yaml` and put instructions in
`agents/support/instruction.md`:

```yaml
version: 1
kind: agent
slug: support
spec:
  name: Support
  modes:
    quick: {name: Quick, model: chat}
```

Optional `access.yaml` can limit usage without creating Plans:

```yaml
quotas:
  daily: {metric: steps, period: 1d, limit: 20}
```

`app.yaml` can set `tool_endpoint` and `event_endpoint` independently. Use
an HTTPS `url` or `var: VARIABLE`. If a variable is missing, the server can
retain only an existing variable-backed address in that Environment and channel.
Pull keeps a matching locator or uses `AIMOUNT_TOOL_URL` or `AIMOUNT_EVENT_URL`.
Webhook signing secrets never appear in the Stack. Select a `speech_to_text`
Model with `transcription: {model: speech}` for dictation; custom speech
Connections use `api: audio_transcriptions`. Testing a speech Connection sends
one second of synthetic silence.

Custom language Connections require an HTTPS `base_url` and explicit `responses`,
`chat_completions`, `anthropic_messages` or `google_generative_ai`. The last two
require an API key. USD cards accept `cached_input_tokens`, `cache_write_tokens`
and `reasoning_tokens` alongside `input_tokens` and `output_tokens` per million.
Model Connections with `provider: custom` and `api: chat_completions` may set
`thinking: disabled` or `output_token_parameter: max_tokens`, independently.
Other providers/APIs reject both fields. Omission keeps the provider's thinking
default and uses `max_completion_tokens` for compatible Chat Completions. Pull
preserves explicit values without writing defaults; plan shows edits to either.
Model credentials use `{api_key: {var: VARIABLE}}` or `{none: {}}`.
`plan` sends no provider keys. Only when the API requests a new key does `apply`
use the named environment variable or ask for hidden input after confirmation.
Use one variable only for the same provider and origin. An active key is retained
even when the environment changes. Replace a revoked key explicitly; ordinary
`apply` cannot restore it. CI must supply all required variables. Keys never enter
pull output or diagnostics. Do not apply an untrusted Stack with access to secrets.

Unknown/duplicate fields, anchors, aliases, tags, unsupported schemas, missing
instructions and empty roots fail validation. Resource slugs are immutable and
must match the filename or Agent directory. Integer fields reject genuine
fractions before conversion. Schema numeric tokens remain exact.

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
token in Aimount Console. Login/logout read fresh
auth state under a short nonblocking native descriptor flock after network waits.
The mode-0600 `auth.json.lock` inode persists; never unlink it during use. Lock
contention exits 2 and requires explicit retry. Link only writes the binding and
its `.gitignore` entry; unlink only removes a valid binding. Both commands
refuse symlinks in `.aimount/app.json`. An unsafe `.gitignore` is left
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
rename or weaken recovery conflict checks.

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

Text mode shows context summaries, an App list, managed file names and apply
results. Errors/warnings are plain text on stderr, not JSON string literals;
unsafe terminal control characters in data are escaped. Explicit `--json`
keeps the machine contract, including help/completion as success-envelope strings.
The shell-internal `__complete` protocol stays raw regardless of `--json`; this
exception is for generated completion scripts, not ordinary command automation.

`--require-empty` conflicts with `--prune`. An unconfirmed empty state returns
`not_empty` (exit 2). The CLI submits the reviewed versions, so a concurrent
change can invalidate the plan. Interactive review goes to stderr; the receipt
goes to stdout. Use `--verbose` for changed slugs or `--json` for scripts.

Apply retains one route/body/read-set/server-Date-derived `s1` key in process
memory. Unknown outcomes, including an Apply request timeout, offer only explicit
identical retry after Retry-After interactively; there is no automatic resend,
replan, rekey or receipt journal.
Leaving loses this memory and does not cancel or roll back server effects.
Noninteractive unknown outcomes fail without another mutation.

API-owned real PostgreSQL/HTTP tests use `AIMOUNT_TEST_APP_CLI` as the absolute
built executable (`TestPostgresEnvironmentHTTP`, `TestDeviceBackendFlow`).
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
