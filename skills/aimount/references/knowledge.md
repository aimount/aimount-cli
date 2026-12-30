# Synchronize one Knowledge folder

Verify the Environment, Storage identity, local root, case-sensitive relative paths and exact destination prefix. Prefer a token limited to that Environment and Storage with `documents:write`. Compare `result.storage_id` from `storage ls` with the intended ID, including on an empty listing. `storage info <slug> <path>` reads one document. Without a path it reads Storage configuration and requires separate permission; skip that read for a documents-only token. The following commands assume the verified binding and Environment:

```sh
aimount storage ls docs faq/ --env staging --json
aimount storage sync docs ./faq --prefix faq/ --env staging --dry-run --json
aimount storage sync docs ./faq --prefix faq/ --env staging --yes --json
aimount storage info docs faq/returns.md --env staging --json
aimount storage search docs 'synthetic returns marker' --env staging --json
```

Run the write only after reviewing the preview. Protect manual documents, including same-path replacements. Omit `--prune` by default. If deletion is requested, preview with the exact prefix and `--prune`, review every remote-only path and obtain explicit authority before proceeding. No prefix means the entire Storage.

HTTP 202 confirms transfer only. Check the intended version is published and searchable, and verify protected paths survived. On partial failure or uncertainty reconcile each path with `storage info`; do not prune or repeat an unknown transfer blindly.
