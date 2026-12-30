# Investigate a missing Tool call

Use read-only evidence for the original Environment, Session, Request and Run. Identify the saved Agent revision, selected Mode, actual Model and Connection where authorized. Compare Tool binding, enabled state, input schema, effective Plan restrictions, available steps, terminal status and whether the last step required an answer without Tools.

Distinguish no Tool offered, Tool offered but not chosen, invalid arguments, authorization refusal, dispatch, successful outcome and uncertain delivery. Check authorized receiver records by ID and timestamp, not conversation contents. A missing Event does not prove a Tool was not sent. `agent status` only observes the operator's own check.

If diagnostics are denied, report the missing `diagnostics` grant and what the current evidence cannot establish. Ask the authorized operator for a redacted observation if necessary. Never use a fresh paid check, webhook redelivery or charge as a diagnostic retry. For an unknown effect reconcile with the receiver before another action.
