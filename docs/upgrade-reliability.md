# Supervisor and upgrade ownership

A running supervisor owns `supervisor.lock` in its state directory using a
nonblocking OS lock. The owner-only regular lock file is retained after exit;
its presence does not mean a process is running. Never delete it to bypass a
live owner. Contention returns the existing `already running` supervisor error
before recovery or socket mutation. Different sockets in the same state directory
still contend. Daemonless `RunOnce` keeps its existing bounded operation contract.

The lock lasts through startup recovery and final worker shutdown. A live socket
from an older release is refused even before RPC is available. Only a proven
stale socket is removed. Closing a listener removes its own socket inode, never
a replacement. Supervisor status includes `pid`, startup `version`, and
`executable_sha256`; CLI status requests time out after five seconds.

## Updating under live work

Replacing the executable is safe at any time: the installer renames a new file
into place and running processes keep the file they started from. An execution
owner finishes on the code it started with; it does not hand off to the new
release. The risk is the journal they all share.

`store.CompatEpoch` names releases that can share a journal concurrently. The
running release asks a verified, staged candidate for its epoch with the internal
`_journal-compat` command. A matching answer installs immediately. A different
answer, or none, waits for owners and returns `live_owners_deferred`, unless
`update now --allow-live-owners` overrides it. A supervisor is not an owner: it
never exits on its own, and the installer restarts a managed one. An unmanaged
supervisor keeps running the release it started with until you restart it.

When an update must wait for owners, the updater holds an exclusive lock on
`install.lock` in the update state directory (`~/.local/state/agentctl/` by
default) from the final owner count until the installer returns. Each owner
command and detached worker takes the same lock shared for an instant at startup,
before it reads stdin or writes anything:

- An owner that passes first is already in the process table, so the count sees
  it and the update defers.
- An owner that arrives later waits. If its executable was replaced, it restarts
  once on the installed release with the same pid, arguments, and stdin.
- After 30 seconds an owner proceeds and reports the warning
  `started_during_update`, with `update_in_progress` and `executable_replaced`
  details. The same warning reports a restart that failed.

`--plan` and help never wait. Owners never create or write the lock file. Never
delete it: an updater and an owner could then lock different files. An updater
that cannot take the lock installs nothing and returns the retryable
`install_lock_failed`. The lock coordinates releases that include it: owners
from earlier releases are only counted, and running `scripts/install.sh` directly
takes no lock. An update that shares the journal epoch does not take it either.

Rules for changes that touch stored records:

- Every release must tolerate records written by the next one. Unknown fields are
  ignored on ordinary reads. A record that a reader must evaluate and cannot is
  skipped, not treated as corruption: on 2026-10-25 a `label_prefix` subscription
  written by v0.16.x failed event appends in running v0.15.x owners
  (`record native event`, exit 70), because each append validates every stored
  subscription.
- While a previous-release owner runs, it delivers nothing to a subscription it
  cannot read. Those events remain in the journal.
- A change the previous release cannot tolerate must bump `store.CompatEpoch`.

`make check-release-skew`, part of `make ci`, enforces the last rule against the
oldest and newest earlier releases in the epoch, since an owner can outlive
several updates. It runs foreground and detached owners and a supervisor from that
release, replaces the executable, restarts the supervisor, writes every subscription scope
from the new release, and requires the owners to complete. It also checks that the older binary can read a Codex Cloud
`cloud_turn_active` outcome written by the new release. These checks use
fixture launchers and do not exercise live provider sessions.

## Managed macOS upgrades

The launchd installer waits up to 30 seconds for the old label **and process** to
exit. It then installs the reviewed plist and verifies the replacement's running
RPC status, state directory, binary digest, and launchd PID (PID binding is
available on current releases). Startup verification is bounded to 120 seconds;
health may remain degraded when an adapter is unavailable. Degraded health is
separate from a failed replacement identity check.

The binary installer retains the previous binary and install manifest until
bootstrap and required launchd reconciliation succeed. On failure it restores
those files and attempts service recovery. Its exit remains nonzero. Fixed
`AGENTCTL_INSTALL_ROLLBACK` values, also exposed as `last_error_rollback` by update
status, distinguish `restored`, `binary_restored_bootstrap_retained`, and
`incomplete`. Bootstrap manages separate transactions: already updated skills
and pointers may remain, and are never described as rolled back. An incomplete
rollback prints a local recovery-backup path; updater state never stores raw
installer output. Abrupt power loss or SIGKILL may require manual recovery.

After a default install commits the binary and manifest, `scripts/install.sh`
asks the installed binary to reconcile `installed_version`. `--binary-only`
does not execute the binary. A failure in default-install bookkeeping leaves the committed
installation intact and emits `AGENTCTL_INSTALL_STATE=stale`; `update now` retries
that reconciliation before a forced release lookup. It remains a clean no-op
when the running version is current. Release lookup falls back from API HTTP 403
or 429 to the public latest-release redirect, accepting only a same-origin tag
for this repository. Archive installation still requires the published checksum.
Update errors expose stable `update_error_code` and allowlisted `safe_cause`
details; raw HTTP and installer output remain out of the response and cache.

This automatic service upgrade contract applies to existing managed launchd
services. It does not install a new service, change native/Multica task authority,
or imply automatic systemd reconciliation.

### macOS code-signing identity and downgrade protection

macOS release binaries are built and signed on a macOS signing host before
archiving and `SHA256SUMS` generation using `scripts/sign_darwin_release.py`
with the stable identifier `io.agentctl.agentctl`, Developer ID Application
identity (`CODESIGN_IDENTITY=auto` selects the latest-expiring valid identity
from the local Keychain; keys are never exported), hardened runtime, and a
secure timestamp. The resulting designated requirement binds the identifier and
Apple Developer ID team (`subject.OU`) rather than a per-build CDHash, so
upgrades keep one stable identity across versions.

- `agentctl update` on macOS verifies the staged candidate's Developer ID
  signature, identifier, hardened runtime, timestamp, non-CDHash designated
  requirement, and (when already Developer ID-signed) matching team identifier
  before executing the candidate, then invokes the candidate's own `_install-self`
  subcommand (which uses installer scripts embedded inside the signed binary
  rather than unauthenticated archive shell scripts). Invalid candidates fail
  closed with `signature_invalid`, clear `Pending`, and are never executed.
- Releases are built, signed, verified, and published in one command on the
  macOS signing host via `make release-publish TAG=vX.Y.Z`
  (`scripts/release-from-tag.sh`).
- `scripts/install.sh` on macOS refuses to replace an existing Developer
  ID-signed binary with an unsigned, ad-hoc, or mismatched-identity binary, even
  under `--force`, unless `--allow-signature-downgrade` is passed explicitly.
  Rolling back to a prior Developer ID-signed release with the same identifier
  and team succeeds normally; transaction rollback restores the prior signed
  binary bytes intact.
- When migrating from an older ad-hoc (`Identifier=a.out`) binary to a signed
  `io.agentctl.agentctl` release, macOS may require a one-time privacy grant
  (for example Removable Volumes or Full Disk Access) for the new stable
  identity. Signing stabilizes identity across subsequent upgrades; it does not
  enroll or grant macOS TCC permissions.
- Linux releases, updates, and installs are unaffected.

## Explicit launcher registration

For an existing user-owned wrapper, first inspect a plan:

```sh
scripts/install-supervisor.sh --agentctl /absolute/bin/agentctl \
  --state-dir /absolute/state/agentctl \
  --register-wrapper /absolute/libexec/supervisor-wrapper.sh \
  --wrapper-interpreter /bin/bash --dry-run --output json
```

Remove `--dry-run` to register and install. Omit `--wrapper-interpreter` for an
executable script; supported explicit interpreters are `/bin/bash` and `/bin/sh`.
The wrapper must forward the supplied supervisor arguments to the reviewed
agentctl binary. Planning never executes it. Existing plist arguments must match
the exact wrapper prefix plus the reviewed supervisor arguments; additional
settings are refused. Registration binds the script and interpreter hashes in
the existing service ownership manifest. Subsequent ordinary upgrades reuse that
launcher and reject changes, even with `--force`; explicitly review and register
again after intentional edits. The wrapper is user-maintained and is not removed
by uninstalling the service.

## Explicit legacy skill adoption

```sh
agentctl --output json bootstrap adopt --harness hermes
agentctl bootstrap adopt --harness hermes --apply --expected-digest sha256:PLAN_DIGEST
```

The first command is read-only. Its result has `path`, `state`, `digest`,
`published_releases`, and `dry_run`. The digest covers every candidate file,
including metadata. The apply result additionally contains `backup` and state
`adopted`. Adoption requires one local harness; `--target-dir` selects an exact
noncanonical skills root. Shared Codex/OMP roots remain shared. Multica runtime
bundles continue to use their existing distribution installer.

Only bundled published release hashes are eligible. An optional release manifest
must match the same release, and an optional ownership marker must bind both
assets. Extra files, edited content, symlinks, or writable-by-others assets return
`conflict` without adoption. The original directory is retained below
`HOME/.local/share/agentctl/adoption-backups`, outside the skill discovery roots,
then replaced
with current embedded assets and ownership metadata. If writing fails, the old
directory is restored or its backup location is reported. A repeated apply with
an old digest is a conflict and does not create another backup. Adoption does not
remove compatibility copies, edit pointers, or change configuration; follow it
with normal bootstrap status/update as appropriate.
