Load this for OpenCode model admission, a queue, or a 429. `agentctl help admission` wins if they differ.

`agentctl help <topic>` wins if this file and help differ.

---

### OpenCode provider admission

- Run `agentctl admission match --harness opencode --model MODEL` to discover a
  configured bucket. An enabled bucket covers native delegate, continue, expert
  run, and fanout by exact recipe model. Set
  `AGENTCTL_ADMISSION_PRIORITY=interactive` on the invoking agentctl to put an
  interactive launch ahead of background FIFO work. Priority is caller
  metadata and is stripped from native children.
- A plan reports admission without reserving a slot. `status` and `recent`
  report `admission.phase=queued` and queue position. A detached receipt can
  report `launch_status=queued`. Collect with `await` or cancel with `cancel`.
  Execution timeout starts at grant. At `max_wait`, native work receives a
  counted over-window lease and a warning. A broken slot sidecar permits an
  uncounted launch with a warning. Reuse the execution ID and request key on
  replay.
- External launchers share the same journal directory and bucket. Call
  `admission acquire --bucket B --holder ID --pid OWNER_PID --no-wait` before
  claiming, check `result.granted`, and release on claim failure or completion.
  Use a stable holder for retries while the owner PID is alive. Feed
  `admission observe --bucket B --attempts N --throttled M --idempotency-key ID`
  with a stable key per batch. Replay the same inputs within one hour to
  recover the receipt as `duplicate: true`.
  `admission status [--bucket B]` is read-only. Add `--format prom` for
  Prometheus text. See `agentctl help admission` and `schema show admission-result`.

