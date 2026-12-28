Load this before expert `run`, prompt delivery, or fanout. `agentctl help run` and `agentctl help fanout` win if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

## Host load

At five-minute load ≥ 1 per CPU, local native launches queue. Use
`delegate --detach` to let the owner wait independently. For portable agent
work only, `run` and `fanout` accept `--state code_only` and optional
`--work coding`. Under load the configured cloud recipe replaces local argv
and receives the separate prompt. Automatic offload requires a clean checkout
matching its origin tracking branch. Keep live credentials, Xcode and desktop
tasks host-bound. `--keep-local REASON` bypasses host pressure and journals
the reason. Provider limits still apply.

`route resolve --work coding --mode t3` ranks configured peers from
`~/.local/state/capacity/host-load.json` for 15 minutes after publication.
`--linked-hosts` overrides the snapshot.

## Expert native path

`run` is for an exact argv you already decided. It does not apply delegate
permission defaults and must not be the path for kicking off a new agent.
Pass native argv exactly after `--`; agentctl does not shell-reparse it.
Without `--adapter`, inference checks configured adapter executables: exact or
resolved paths outrank basename matches, then built-in executable names apply.
Equal-strength matches across harnesses refuse with `run_adapter_ambiguous`;
pass `--adapter` explicitly. This never adds permission flags to expert argv:

```bash
agentctl run -- codex exec --json "<bounded objective>"
agentctl run -- cursor-agent --print --output-format stream-json --trust "<bounded objective>"
agentctl run -- cursor-agent --print --output-format stream-json --mode ask --trust "<bounded read-only question>"
agentctl run -- omp -p --mode json "<bounded objective>"
agentctl run -- opencode run --format json --model provider/model "<bounded objective>"
```

For a reusable multi-line prompt, select an explicit source and delivery
mechanism. Prompt bytes are bounded and are not persisted by agentctl:

```bash
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- codex exec --json
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust
agentctl run --prompt-stdin --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust < "/absolute/path/task.md"
agentctl run --prompt-stdin --prompt-delivery stdin -- codex exec --json - < "$PWD/task.md"
agentctl run --prompt-file "$PWD/task.md" --prompt-delivery argv -- opencode run --format json --model provider/model --
```

OpenCode answer extraction requires the noninteractive `run --format json`
form, a final `step_finish` with `part.reason: "stop"`, and exit 0. Completed
final-step text takes precedence. Morph DeepSeek V4.1 Flash recipes add
`--thinking` so a textless stopped step can return the answer after `</think>`
from a completed reasoning part on the same assistant message. For expert
`run`, select the exact DeepSeek `--model` and add `--thinking` before the native
`--` prompt separator. The stored source is `assistant_reasoning_fallback`.
The reasoning before the marker is discarded. Unmarked reasoning and empty
or punctuation-only suffixes leave the missing-answer failure in place.
Answer buffering is capped at a 1 MiB UTF-8
prefix; excess text is discarded and the result is marked truncated.
Missing/non-stop finishes fail without
returning partial text; other invocations are not result-capable. Cancellation goes through the
live owner. Delegated turns can continue with the recorded session via `run --session`;
expert `run` adds no permission flag.
Granted coding delegation adds OpenCode v2 `--auto`, reports constrained because
explicit denials remain enforced, and refuses `read_only`. Structured 429 retry
events retain attempt/delay/provider-type/status metadata without provider text;
numeric step token counters accumulate into execution `token_usage`. An unresolved
`provider.invalid-request` becomes nonretryable `opencode_provider_invalid_request`
(provider kind) with a fixed message; it does not prove a cwd collision.

Never infer prompt delivery from an adapter name. Use `argv` only for a native
form that expects a positional prompt and `stdin` only for a verified
stdin-reading form. Use `agentctl fanout --manifest <path>` to delegate shared
or distinct tasks through explicit native argv vectors. It is foreground-owned,
returns independent child IDs, and never synthesizes results or creates a group
authority. The v1 manifest requires `schema_version`, `children[].argv`, and a
shared or per-child `prompt_file`. Child prompts replace the shared prompt;
`prompt_delivery` also supports a child override. Optional unique child `name`
values correlate responses; shared and child `labels` persist for rediscovery.
Prompt paths and explicit relative child working directories are manifest-relative;
an omitted child `cwd` inherits the invoking directory.

Every batch preflights all children before any task launch. Preflight can run
native read-only version probes and is not an atomic launch reservation.
`--fail-fast` cancels admitted siblings and skips queued children. Inspect
`launch_attempted`, `recorded`, `state`, and `error` separately: an allocated ID
or an attempted launch is not proof of a journaled execution or successful work.
On failure the report is in `error.details.fanout`. Existing IDs conflict;
fan-out has no automatic replay, retry, or restart durability. Do not blindly
rerun a partially executed manifest. Collect journaled results individually.
Discover the normative shape and limits with `agentctl help fanout` and
`agentctl schema list`.

`run` has no default wall-clock timeout. Add `--timeout` only when the caller
requires a bound. Native work remains owned by the invoking agentctl process;
the callback supervisor does not change launch ownership or durability.

For native work that must outlive this process, use structured `delegate --detach`.
For Multica-owned durable tasks, use `dispatch`. Do not
pass `run --background`; that flag is rejected because agents treat its
journaled exit 0 as task completion. Parent-background a foreground
`agentctl run` when the parent already owns process lifetime.

```bash
agentctl run --label review --prompt-file "$PWD/task.md" --prompt-delivery argv -- cursor-agent --print --output-format stream-json --trust
agentctl recent --state nonterminal --liveness alive --label review
agentctl recent --liveness unreachable
agentctl recent --unreconciled
```

