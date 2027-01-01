# Verify a client integration

Check installed SDK exports and the application's authentication boundary. Use `app connect` only if a backend credential is needed and the operator authorizes issuance. Verify the API, Environment, private output path and ignored-file policy first. Do not display the file. On uncertain issuance inspect the credential inventory before any replacement.

Use `createAssistantAPI` from `aimount/assistant/server` on the backend. Derive a stable, case-sensitive User ID from the authenticated product account, never a request-supplied identity. Issue a one-hour User Token through `assistant.user(id).createToken({ upsert: {} })`. Keep the App API Key server-side. Return the token privately to that same signed-in User. Refresh via the authenticated backend. Use `aimount/assistant/client` or `@aimount/react/assistant` with that token in the product. Confirm generated names with `aimount generate --check` when configured.

After approval, send a synthetic question through the product. Verify the final Runtime answer, Session continuity and separation from another test account. Report only safe IDs and the result. Acceptance, a partial stream or a Console/CLI employee check is not integration success. After disconnection recover by original Request ID or the SDK operation's supported recovery, never a fresh send.
