#!/usr/bin/env bash
# Build, Developer ID sign, security-scan, and publish a tagged release from a
# clean detached export of the exact tag into a fresh per-release directory.

set -euo pipefail

ROOT="$(cd -- "$(dirname -- "$0")/.." && pwd)"
TAG=
DRY_RUN=0
KEEP_DIR=0

die() { printf 'error: %s\n' "$*" >&2; exit 2; }
usage() {
  cat <<'EOF'
usage: scripts/release-from-tag.sh <vX.Y.Z> [--dry-run] [--keep-dir]

Exports the exact Git tag into a fresh temporary workspace on macOS, builds and
Developer ID signs all release targets with the go.mod Go toolchain, runs
check-release-security (checksums, signature checks, govulncheck), and publishes
the verified assets via scripts/publish-release.sh unless --dry-run is set.
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1; shift ;;
    --keep-dir) KEEP_DIR=1; shift ;;
    --help|-h) usage; exit 0 ;;
    -*) die "unknown option: $1" ;;
    *)
      [ -z "$TAG" ] || die "unexpected extra argument: $1"
      TAG=$1; shift
      ;;
  esac
done

[ -n "$TAG" ] || { usage >&2; exit 2; }
case "$TAG" in
  v[0-9]*.[0-9]*.[0-9]*)
    [[ "$TAG" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die "exact semver tag vX.Y.Z is required: $TAG"
    ;;
  *) die "exact semver tag vX.Y.Z is required: $TAG" ;;
esac

[ "$(uname -s)" = Darwin ] || die 'signed multi-platform releases must be built on macOS'
git -C "$ROOT" rev-parse -q --verify "refs/tags/$TAG^{commit}" >/dev/null || die "tag does not exist locally: $TAG (fetch or create it first)"

work=$(mktemp -d "${TMPDIR:-/tmp}/agentctl-release-${TAG}.XXXXXX")
cleanup() {
  if [ "$KEEP_DIR" -eq 0 ]; then
    rm -rf "$work"
  else
    printf 'retained release workspace: %s\n' "$work" >&2
  fi
}
trap cleanup EXIT

mkdir -p "$work/src" "$work/dist"
git -C "$ROOT" archive "$TAG" | tar -x -C "$work/src"

if [ -z "${GOTOOLCHAIN:-}" ] && [ -f "$work/src/go.mod" ]; then
  go_mod_ver=$(awk '/^go / {print "go"$2; exit}' "$work/src/go.mod")
  if [ -n "$go_mod_ver" ]; then
    export GOTOOLCHAIN="$go_mod_ver"
  fi
fi

make -C "$work/src" release VERSION="$TAG" DIST_DIR="$work/dist"
make -C "$work/src" check-release-security DIST_DIR="$work/dist"

if [ "$DRY_RUN" -eq 1 ]; then
  printf 'dry-run verified release %s in %s\n' "$TAG" "$work/dist"
  cat "$work/dist/SHA256SUMS"
  exit 0
fi

"$work/src/scripts/publish-release.sh" "$TAG" "$work/dist"
