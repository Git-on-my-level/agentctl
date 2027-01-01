Load this before a Hermes launch or an unattended permission audit. Do not add `--run-budget` from help alone.

`agentctl help <topic>` wins if this file and help differ.

---

## Unattended launch audit and Hermes

Codex delegate recipes add `--skip-git-repo-check`. Coding always uses
`--sandbox workspace-write` and `-c approval_policy="never"`, with or without
the unattended coding grant; `read_only` uses `--sandbox read-only` and the
same approval policy. A command requiring interactive approval fails in-turn
as `native_command_declined`; no generated command allowlist expands its
permissions.
Older/expert trust failures report `codex_git_repo_check_required`.
Native approval/permission attention carries a diagnostic and repair action.
For a local native execution, a typed attention event starts a 10-minute
watchdog; actual running-turn activity resets it, while unrelated stderr and
health events do not. If the attention remains unresolved, agentctl cancels the
process and reports `native_approval_wait_timeout`. Inspect attention evidence,
review native policy, and retry with a new request key. Waiting cannot approve
a native prompt.
OpenCode --auto and ZCode yolo retain native checks; their complete headless
approval behavior is unknown. Do not infer broader grants from permission labels.

Configured Hermes preferences support exact models (for example
`{"harness":"hermes","model":"glm-5.3-flash"}`). The recipe uses
`hermes chat --format stream-json --model MODEL --query-file -` with managed
stdin closed after the query. Reasoning maps to `--reasoning`; service speed
and read_only are refused. The coding grant adds `--yolo`, with permissions
still constrained. Only successful terminal `result.text` is an answer;
text deltas, tool output, stderr and late failed process exits are not answers.
Continuation uses `--resume` without model, reasoning, yolo or other creation
overrides. Provider-backed success and resume are not verified on the audit host;
resume is degraded and interrupt steering unavailable. Do not add `--run-budget`
from help alone: the installed gateway rejected it. `recent --summary` includes
`by_model` from recorded resolved models, with `unknown` otherwise, and
`token_usage_by_model` and `token_usage_by_account` for recorded numeric usage.
`runs_without_token_usage_by_adapter` counts terminal executions missing usage.
`saturated: true` marks a counter that exceeded the exact-total bound.
