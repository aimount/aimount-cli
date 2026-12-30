# Limit access or spending

Read the current Environment's `access.yaml` and the effective Agent/Mode definitions. Check assigned versus inherited Plan, default Mode, Tool and Storage restrictions, quota filters, period, metric and current balances where authorized. Model cost is distinct from client price. Intersecting rules all apply. A technical step ceiling is not a spending limit.

Change only the requested rules. Keep unrelated Plans, Quotas and overrides. Omission retains Access; explicit removal can reassign Users, close balances and cancel pending Grants. Review those effects and the fallback Plan in `plan --json`. Use [apply](apply.md) once for the combined graph. Do not grant or reset a balance as a substitute for policy.

Verify the saved rules and both permitted and excluded Modes with an approved test identity. Report any behavior unverified for other Users. An employee check changes only the employee's profile and incurs ordinary usage.
