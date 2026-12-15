#!/usr/bin/env bash
# Install an explicitly supplied agentctl binary into a user-owned prefix.
# This script never downloads code or reads agentctl config, journal, or
# credentials. After a committed install, the installed binary reconciles its
# version record. The default path delegates portable-skill reconciliation to
# the exact installed binary.

set -euo pipefail

INSTALL_STAGE=validation
trap 'printf "AGENTCTL_INSTALL_STAGE=%s\n" "$INSTALL_STAGE" >&2' ERR

PREFIX=${PREFIX:-}
BINARY_NAME=${BINARY_NAME:-agentctl}
SOURCE=
FORCE=0
DRY_RUN=0
BINARY_ONLY=0
REQUIRE_SIGNED=0
ALLOW_SIGNATURE_DOWNGRADE=0
CODESIGN_IDENTIFIER=${CODESIGN_IDENTIFIER:-io.agentctl.agentctl}

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
SUPERVISOR_INSTALLER="$SCRIPT_DIR/install-supervisor.sh"

die() { printf 'AGENTCTL_INSTALL_STAGE=%s\n' "$INSTALL_STAGE" >&2; printf 'error: %s\n' "$*" >&2; exit 2; }
usage() {
  cat <<'EOF'
usage: scripts/install.sh --binary PATH [--prefix DIR] [--force] [--dry-run]
       [--binary-only] [--require-signed] [--allow-signature-downgrade]

The default prefix is ~/.local. The destination is PREFIX/bin/agentctl;
only the managed install manifest under PREFIX/share/agentctl is created.
By default, the installed binary reconciles the portable skill in every
detected harness root. Use --binary-only to skip that reconciliation.
On macOS, replacing an existing Developer ID-signed executable with an
unsigned, ad-hoc, or mismatched binary is refused unless
--allow-signature-downgrade is supplied explicitly.
EOF
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    die 'sha256sum or shasum is required'
  fi
}

safe_absolute_path() {
  local path=$1 current=/ remainder component
  case "$path" in /*) ;; *) return 1 ;; esac
  case "$path" in *//*|*'/./'*|*'/../'*|*'/.'|*'/..') return 1 ;; esac
  remainder=${path#/}
  while [ -n "$remainder" ]; do
    component=${remainder%%/*}
    if [ "$remainder" = "$component" ]; then remainder=; else remainder=${remainder#*/}; fi
    [ -n "$component" ] || continue
    current=${current%/}/$component
    [ ! -L "$current" ] || return 1
  done
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --binary)
      [ "$#" -ge 2 ] || die '--binary needs a value'
      SOURCE=$2; shift 2
      ;;
    --prefix)
      [ "$#" -ge 2 ] || die '--prefix needs a value'
      PREFIX=$2; shift 2
      ;;
    --name)
      [ "$#" -ge 2 ] || die '--name needs a value'
      BINARY_NAME=$2; shift 2
      ;;
    --force) FORCE=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --binary-only) BINARY_ONLY=1; shift ;;
    --require-signed) REQUIRE_SIGNED=1; shift ;;
    --allow-signature-downgrade) ALLOW_SIGNATURE_DOWNGRADE=1; shift ;;
    --help|-h) usage; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

if [ -z "$PREFIX" ]; then
  [ -n "${HOME:-}" ] || die 'HOME is required unless --prefix is supplied'
  PREFIX="$HOME/.local"
fi

case "$(uname -s)" in
  Darwin|Linux) ;;
  *) die 'only macOS and Linux are supported' ;;
esac
[ "$(id -u)" -ne 0 ] || die 'refusing to run as root; choose a user-owned --prefix'
[ -n "$SOURCE" ] || die '--binary is required; install never downloads an artifact'
[ -f "$SOURCE" ] || die "binary does not exist: $SOURCE"
[ -x "$SOURCE" ] || die "binary is not executable: $SOURCE"
source_absolute=$SOURCE
case "$source_absolute" in
  /*) ;;
  *) source_absolute="$(CDPATH='' cd -- "$(dirname -- "$source_absolute")" && pwd)/$(basename -- "$source_absolute")" || die "cannot resolve binary path: $SOURCE" ;;
esac
case "$BINARY_NAME" in
  ''|*/*) die '--name must be a simple executable name' ;;
esac
[ -n "$PREFIX" ] || die '--prefix cannot be empty'
safe_absolute_path "$PREFIX" || die "prefix must be an absolute clean path without symlink components: $PREFIX"

bindir=$PREFIX/bin
sharedir=$PREFIX/share/agentctl
target=$bindir/$BINARY_NAME
manifest=$sharedir/install-manifest

# Refuse symlinked installation directories before mkdir/copy. Checking after
# mkdir would allow a symlinked bindir/share directory to redirect writes.
[ ! -L "$target" ] || die "refusing symlinked executable: $target"
[ ! -L "$manifest" ] || die "refusing symlinked manifest: $manifest"
[ ! -L "$bindir" ] || die "refusing symlinked bin directory: $bindir"
[ ! -L "$sharedir" ] || die "refusing symlinked share directory: $sharedir"

managed=0
if [ -e "$target" ] || [ -L "$target" ]; then
  if [ -f "$manifest" ] && grep -Fqx "target=$target" "$manifest" 2>/dev/null; then
    managed=1
  fi
  if [ "$managed" -eq 0 ] && [ "$FORCE" -ne 1 ]; then
    die "refusing to overwrite unmanaged executable: $target (use --force only after inspection)"
  fi
fi
if [ -e "$manifest" ] && ! grep -Fqx 'manifest_version=1' "$manifest" 2>/dev/null && [ "$FORCE" -ne 1 ]; then
  die "refusing to overwrite unmanaged manifest: $manifest"
fi

# On macOS, inspect Developer ID code-signing identity and prevent silent
# substitution of an ad-hoc, unsigned, or mismatched build. Linux is unaffected.
darwin_developer_id_identity() {
  local candidate=$1 req meta id team dr
  req='anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists'
  /usr/bin/codesign --verify --strict "-R=$req" "$candidate" >/dev/null 2>&1 || return 1
  meta=$(/usr/bin/codesign --display --verbose=2 "$candidate" 2>&1) || return 1
  id=$(printf '%s\n' "$meta" | sed -n 's/^Identifier=//p' | head -n 1)
  team=$(printf '%s\n' "$meta" | sed -n 's/^TeamIdentifier=//p' | head -n 1)
  [ -n "$id" ] || return 1
  case "$team" in
    [A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9][A-Z0-9]) ;;
    *) return 1 ;;
  esac
  printf '%s\n' "$meta" | grep -Eq '^Timestamp=[^[:space:]]' || return 1
  if printf '%s\n' "$meta" | grep -Eqi '^Timestamp=none$'; then
    return 1
  fi
  printf '%s\n' "$meta" | grep -Eq 'flags=0x[0-9a-f]+\(([^)]*,)?runtime(,|\))' || return 1
  dr=$(/usr/bin/codesign --display -r - "$candidate" 2>&1) || return 1
  printf '%s\n' "$dr" | grep -Fq "identifier \"$id\"" || return 1
  printf '%s\n' "$dr" | grep -Fq "certificate leaf[subject.OU] = $team" || return 1
  if printf '%s\n' "$dr" | grep -Fqi 'cdhash'; then
    return 1
  fi
  printf '%s %s\n' "$id" "$team"
}

if [ "$(uname -s)" = Darwin ]; then
  if [ "$REQUIRE_SIGNED" -eq 1 ]; then
    source_sig=$(darwin_developer_id_identity "$source_absolute") || die "refusing to install unsigned or non-Developer-ID macOS binary: $SOURCE"
    [ "${source_sig%% *}" = "$CODESIGN_IDENTIFIER" ] || die "refusing macOS binary with unexpected code identifier (${source_sig%% *}, want $CODESIGN_IDENTIFIER): $SOURCE"
  fi
  if [ -f "$target" ] && target_sig=$(darwin_developer_id_identity "$target"); then
    if [ "$ALLOW_SIGNATURE_DOWNGRADE" -ne 1 ]; then
      source_sig=$(darwin_developer_id_identity "$source_absolute") || die "refusing to replace Developer ID-signed executable ($target_sig) with an unsigned or ad-hoc binary (use --allow-signature-downgrade only for intentional local testing)"
      [ "$source_sig" = "$target_sig" ] || die "refusing to replace Developer ID-signed executable ($target_sig) with mismatched identity ($source_sig)"
    fi
  fi
fi

supervisor_required=0
supervisor_manifest=
supervisor_state_dir=
supervisor_launch_agents=

# A managed launchd supervisor refers to the binary by absolute path. When
# that path is the binary being replaced, reconcile it with the sibling
# installer. Inspect and validate the manifest before changing the binary so
# a missing helper or a conflicting supervisor cannot leave a stale service.
inspect_supervisor() {
  [ "$BINARY_ONLY" -eq 0 ] || return 0
  [ -n "${HOME:-}" ] || return 0
  case "$HOME" in /*) ;; *) return 0 ;; esac
  supervisor_launch_agents="$HOME/Library/LaunchAgents"
  supervisor_manifest="$supervisor_launch_agents/io.agentctl.supervisor.agentctl-manifest"
  if [ ! -e "$supervisor_manifest" ] && [ ! -L "$supervisor_manifest" ]; then
    return 0
  fi
  [ ! -L "$supervisor_manifest" ] || die "refusing symlinked supervisor manifest: $supervisor_manifest"
  [ -f "$supervisor_manifest" ] || die "refusing non-file supervisor manifest: $supervisor_manifest"
  manifest_agentctl=$(sed -n 's/^agentctl=//p' "$supervisor_manifest")
  [ "$manifest_agentctl" = "$target" ] || return 0
  grep -Fqx 'manifest_version=1' "$supervisor_manifest" || die "refusing conflicting supervisor manifest: $supervisor_manifest"
  grep -Fqx 'managed_by=agentctl-supervisor' "$supervisor_manifest" || die "refusing conflicting supervisor manifest: $supervisor_manifest"
  grep -Fqx 'label=io.agentctl.supervisor' "$supervisor_manifest" || die "refusing conflicting supervisor manifest: $supervisor_manifest"
  expected_plist="$supervisor_launch_agents/io.agentctl.supervisor.plist"
  manifest_plist=$(sed -n 's/^plist=//p' "$supervisor_manifest")
  [ "$manifest_plist" = "$expected_plist" ] || die "refusing conflicting supervisor manifest: $supervisor_manifest"
  supervisor_state_dir=$(sed -n 's/^state_dir=//p' "$supervisor_manifest")
  [ -n "$supervisor_state_dir" ] || die "refusing supervisor manifest without state_dir: $supervisor_manifest"
  case "$supervisor_state_dir" in /*) ;; *) die "refusing relative supervisor state_dir: $supervisor_state_dir" ;; esac
  [ -x "$SUPERVISOR_INSTALLER" ] || die "supervisor reconciliation helper unavailable: $SUPERVISOR_INSTALLER"
  supervisor_required=1
}

reconcile_supervisor() {
  [ "$supervisor_required" -eq 1 ] || return 0
  local agentctl_path=$1 plan_path=$2 dry_flag=${3:-}
  local args=(--agentctl "$agentctl_path" --plan-with "$plan_path" --state-dir "$supervisor_state_dir" --output json)
  [ -n "$dry_flag" ] && args+=("$dry_flag")
  "$SUPERVISOR_INSTALLER" "${args[@]}" >/dev/null || die "supervisor reconciliation failed for $agentctl_path"
}

if [ "$BINARY_ONLY" -eq 0 ]; then
  # The source is the only executable available before the replacement. Its
  # dry-run is the transaction preflight for both normal installs and --dry-run
  # invocations; it must not write harness state.
  INSTALL_STAGE=bootstrap_preflight
  "$source_absolute" bootstrap update --dry-run >/dev/null || die 'bootstrap update preflight failed; refusing to mutate the binary'
fi
INSTALL_STAGE=supervisor_preflight
inspect_supervisor
# A managed supervisor normally points at the currently installed target, so
# the reviewed service executable stays "$target" for the ownership dry-run;
# the source path is intentionally different and would correctly fail manifest
# binding. The plan itself must come from the replacement binary: the target
# still holds the version being replaced, and preflighting its plan would judge
# the outgoing binary against the incoming supervisor contract and refuse every
# upgrade that adds a plan field. If the target was deleted, restoring it is the
# recovery prerequisite, so defer the helper invocation until the replacement
# exists.
if [ -x "$target" ]; then
  reconcile_supervisor "$target" "$source_absolute" --dry-run
fi

if [ "$DRY_RUN" -eq 1 ]; then
  printf 'would install %s -> %s\n' "$SOURCE" "$target"
  exit 0
fi

INSTALL_STAGE=binary_replace
umask 077
mkdir -p "$bindir" "$sharedir"

# Keep old executable bytes until every required service check has passed.
# Bootstrap owns separate file transactions; if it ran, report that its new
# assets remain instead of claiming a whole-install rollback.
transaction=$(mktemp -d "$sharedir/.install-transaction.XXXXXX")
old_binary=0
old_manifest=0
[ ! -f "$target" ] || { cp -p "$target" "$transaction/binary"; old_binary=1; }
[ ! -f "$manifest" ] || { cp -p "$manifest" "$transaction/manifest"; old_manifest=1; }
committed=0
bootstrap_attempted=0
binary_changed=0
tmp=
manifest_tmp=
finish_transaction() {
  rc=$?
  trap - EXIT
  if [ "$committed" -eq 0 ] && [ "$binary_changed" -eq 1 ]; then
    restored=1
    if [ "$old_binary" -eq 1 ]; then mv -f "$transaction/binary" "$target" || restored=0; else rm -f "$target" || restored=0; fi
    if [ "$old_manifest" -eq 1 ]; then mv -f "$transaction/manifest" "$manifest" || restored=0; else rm -f "$manifest" || restored=0; fi
    service_restored=1
    if [ "$supervisor_required" -eq 1 ] && [ "$INSTALL_STAGE" = supervisor_apply ]; then
      if [ "$restored" -eq 1 ] && [ "$old_binary" -eq 1 ]; then
        "$SUPERVISOR_INSTALLER" --agentctl "$target" --plan-with "$source_absolute" --state-dir "$supervisor_state_dir" --output json >/dev/null || service_restored=0
      else service_restored=0; fi
    fi
    if [ "$restored" -eq 0 ] || [ "$service_restored" -eq 0 ]; then
      printf 'AGENTCTL_INSTALL_ROLLBACK=incomplete\n' >&2
      printf 'recovery backup: %s\n' "$transaction" >&2
    else
      if [ "$bootstrap_attempted" -eq 1 ]; then
        printf 'AGENTCTL_INSTALL_ROLLBACK=binary_restored_bootstrap_retained\n' >&2
      else printf 'AGENTCTL_INSTALL_ROLLBACK=restored\n' >&2; fi
      rm -rf "$transaction"
    fi
  else rm -rf "$transaction"; fi
  [ -z "$tmp" ] || rm -f "$tmp"
  [ -z "$manifest_tmp" ] || rm -f "$manifest_tmp"
  exit "$rc"
}
trap finish_transaction EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

tmp=$(mktemp "$bindir/.agentctl-install.XXXXXX")
cp "$SOURCE" "$tmp"
chmod 0755 "$tmp"
mv -f "$tmp" "$target"
binary_changed=1

INSTALL_STAGE=manifest_write
hash=$(sha256_file "$target")
manifest_tmp=$(mktemp "$sharedir/.install-manifest.XXXXXX")
{
  printf '%s\n' 'manifest_version=1'
  printf 'target=%s\n' "$target"
  printf 'sha256=%s\n' "$hash"
} >"$manifest_tmp"
chmod 0600 "$manifest_tmp"
mv -f "$manifest_tmp" "$manifest"


if [ "$BINARY_ONLY" -eq 0 ]; then
  # Run the exact binary now installed, not the caller-supplied source path.
  INSTALL_STAGE=bootstrap_apply
  bootstrap_attempted=1
  "$target" bootstrap update || die 'bootstrap update failed after binary installation'
  INSTALL_STAGE=supervisor_apply
  reconcile_supervisor "$target" "$target"
fi

committed=1
if [ "$BINARY_ONLY" -eq 0 ] && ! "$target" _update-installed >/dev/null; then
  # The binary and manifest are committed. A state-cache problem must not
  # describe the installation as rolled back; update now can reconcile it.
  printf 'AGENTCTL_INSTALL_STATE=stale\n' >&2
fi
printf 'installed %s\n' "$target"
