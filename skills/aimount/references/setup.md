# First setup

1. Check `aimount org list --json` and `aimount app list --org "$ORG" --json` with personal access on the trusted API. No membership requires personal registration or explicit invitation acceptance in Console. A failed or partial listing does not establish emptiness.
2. Create only when requested. A human can authorize `aimount auth login --app-create` interactively. `aimount app create --org "$ORG" --name "$NAME" --slug "$SLUG" --json` creates Production. Read `result.app.id` and `result.production_id`. If the reply is lost, inspect the inventory before another creation. Linking the directory is separate and optional.
3. Check `status` against the returned IDs. Use [configuration](configuration.md) then [apply](apply.md). An empty Environment needs no Plan. Check one available saved Mode with authorized `agent test` or verify the first [integrated answer](integration.md). Report which path worked.
