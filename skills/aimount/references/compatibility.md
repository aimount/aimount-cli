# Compatibility and installation

The previous seven local workflows were verified with the Environment CLI at `09b1f30` and the `aimount` SDK source at `655fd22` (`0.1.0-beta.0` package metadata). The new headless candidate instead requires `createAssistantAPI` on both direct entries and, for React, `@aimount/react/assistant` with matching `aimount` and React peers. The historical root `@aimount/react` is not that adapter. These are source revisions, not minimum public versions. A public compatible release has not been verified. Do not prescribe an npm install or claim that a newer tag works by version alone.

Use the official `https://github.com/aimount/aimount-cli` checkout at the **same reviewed revision as the binary**. From the repository root, for a host that discovers `.agents/skills`:

```sh
sh skills/aimount/check-cli.sh
mkdir -p "$HOME/.agents/skills"
test ! -e "$HOME/.agents/skills/aimount" && test ! -L "$HOME/.agents/skills/aimount" &&
  cp -R skills/aimount "$HOME/.agents/skills/aimount"
```

For an update, verify the next revision and CLI first. Move the old directory outside the discovery root as a backup, install the new directory, restart discovery, then run `sh "$HOME/.agents/skills/aimount/check-cli.sh"`. Restore the backup if installation or verification fails. Keep exactly one discoverable `aimount` Skill.

The check is offline. It verifies executable command capabilities; it does not verify remote permissions, releases or the API. For integration also resolve the installed SDK's `aimount/assistant/server` and `aimount/assistant/client` exports from the consumer and type-check the intended calls before provisioning keys.
