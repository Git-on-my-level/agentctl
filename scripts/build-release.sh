#!/usr/bin/env bash
# Build deterministic release archives for supported targets.
# Linux targets require no network access or credentials. macOS targets require
# macOS and a local Keychain Developer ID Application identity (CODESIGN_IDENTITY=auto
# by default; use CODESIGN_IDENTITY=- only for local ad-hoc testing).

set -euo pipefail

ROOT="$(cd -- "$(dirname -- "$0")/.." && pwd)"
OUT_DIR=${OUT_DIR:-"$ROOT/dist"}
MAIN_PKG=${MAIN_PKG:-./cmd/agentctl}
VERSION=${VERSION:-}
TARGETS=${TARGETS:-}
PYTHON=${PYTHON:-python3}
CODESIGN_IDENTIFIER=${CODESIGN_IDENTIFIER:-io.agentctl.agentctl}
CODESIGN_IDENTITY=${CODESIGN_IDENTITY:-auto}
# Space-separated per-release-line minimums: each listed Go line must meet its
# own fixed patch (GO-2026-7049/7051/7052 are fixed in 1.26.12 and 1.27.5). A line older
# than every listed line is rejected; a line newer than every listed line passes.
MIN_RELEASE_GO_VERSION=${MIN_RELEASE_GO_VERSION:-go1.26.12 go1.27.5}

die() { printf 'error: %s\n' "$*" >&2; exit 2; }
usage() {
  cat <<'EOF'
usage: scripts/build-release.sh [--output-dir DIR] [--version VERSION]
                           [--targets 'GOOS/GOARCH ...']

No network access or credentials are used. MAIN_PKG, VERSION, TARGETS, and
SOURCE_DATE_EPOCH may also be supplied through the environment.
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

while [ "$#" -gt 0 ]; do
  case "$1" in
    --output-dir)
      [ "$#" -ge 2 ] || die '--output-dir needs a value'
      OUT_DIR=$2; shift 2
      ;;
    --version)
      [ "$#" -ge 2 ] || die '--version needs a value'
      VERSION=$2; shift 2
      ;;
    --targets)
      [ "$#" -ge 2 ] || die '--targets needs a value'
      TARGETS=$2; shift 2
      ;;
    --help|-h) usage; exit 0 ;;
    *) die "unknown option: $1" ;;
  esac
done

command -v go >/dev/null 2>&1 || die 'Go is required'
command -v "$PYTHON" >/dev/null 2>&1 || die "Python is required to create deterministic archives: $PYTHON"
[ -f "$ROOT/go.mod" ] || die 'go.mod is required for a release build'
go_version=$(go env GOVERSION)
"$PYTHON" - "$go_version" "$MIN_RELEASE_GO_VERSION" <<'PY' ||
import re
import sys

def version(value):
    match = re.fullmatch(r"go(\d+)\.(\d+)(?:\.(\d+))?", value)
    if not match:
        raise SystemExit(2)
    return tuple(int(part or 0) for part in match.groups())

found = version(sys.argv[1])
minimums = [version(item) for item in sys.argv[2].split()]
if not minimums:
    raise SystemExit(2)
same_line = [m for m in minimums if m[:2] == found[:2]]
if same_line:
    raise SystemExit(0 if found >= max(same_line) else 1)
raise SystemExit(0 if found[:2] > max(m[:2] for m in minimums) else 1)
PY
case "$?" in
  0) ;;
  1) die "Go release line minimums not met (found $go_version, required per line: $MIN_RELEASE_GO_VERSION)" ;;
  *) die "could not compare Go versions: found $go_version, minimum $MIN_RELEASE_GO_VERSION" ;;
esac
if [ -z "${TARGETS:-}" ] && [ -f "$ROOT/packaging/release-targets.txt" ]; then
  TARGETS=$(sed -e 's/#.*//' -e '/^[[:space:]]*$/d' "$ROOT/packaging/release-targets.txt" | tr '\n' ' ')
fi
TARGETS=${TARGETS:-"darwin/amd64 darwin/arm64 linux/amd64 linux/arm64"}
if [ -z "$VERSION" ]; then
  VERSION=$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || printf '%s' dev)
fi
case "$VERSION" in
  ''|*[!A-Za-z0-9._+-]*) die "version contains unsupported filename characters: $VERSION" ;;
esac
case "${BINARY_NAME:-agentctl}" in
  ''|*/*|*[!A-Za-z0-9._+-]*) die 'BINARY_NAME must be a simple filename' ;;
esac

if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
  SOURCE_DATE_EPOCH=$(git -C "$ROOT" show -s --format=%ct HEAD 2>/dev/null || printf '%s' 0)
fi
export SOURCE_DATE_EPOCH

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd -- "$OUT_DIR" && pwd)"
staging=$(mktemp -d "$OUT_DIR/.agentctl-release.XXXXXX")
trap 'rm -rf "$staging"' EXIT

[ -f "$ROOT/LICENSE" ] || die 'LICENSE is required for release archives'
for required in \
  README.md NOTICE \
  scripts/install.sh scripts/uninstall.sh \
  scripts/install-supervisor.sh scripts/uninstall-supervisor.sh \
  scripts/install-systemd-supervisor.sh scripts/uninstall-systemd-supervisor.sh \
  skills/agentctl-portable/SKILL.md skills/agentctl-portable/references/structured-delegation.md; do
  [ -f "$ROOT/$required" ] || die "required release file is missing: $required"
done

if [ "$(uname -s)" != Darwin ]; then
  for target in $TARGETS; do
    case "$target" in
      darwin/*) die "darwin release targets require macOS for Developer ID signing (pass --targets 'linux/amd64 linux/arm64' on Linux)" ;;
    esac
  done
fi

archive_files=
for target in $TARGETS; do
  case "$target" in
    */*) ;;
    *) die "target must be GOOS/GOARCH: $target" ;;
  esac
  goos=${target%%/*}
  goarch=${target#*/}
  case "$goos/$goarch" in
    darwin/amd64|darwin/arm64|linux/amd64|linux/arm64) ;;
    *) die "unsupported release target: $target" ;;
  esac

  binary_name=${BINARY_NAME:-agentctl}
  package_name="${binary_name}_${VERSION}_${goos}_${goarch}"
  package_dir="$staging/$package_name"
  mkdir -p "$package_dir"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -C "$ROOT" -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$VERSION" \
      -o "$package_dir/$binary_name" "$MAIN_PKG"
  if [ "$goos" = darwin ]; then
    [ "$(uname -s)" = Darwin ] || die "darwin release targets require macOS for Developer ID signing (pass --targets 'linux/amd64 linux/arm64' on Linux)"
    "$PYTHON" "$ROOT/scripts/sign_darwin_release.py" \
      --identifier "$CODESIGN_IDENTIFIER" --identity="$CODESIGN_IDENTITY" \
      "$package_dir/$binary_name"
  fi

  cp "$ROOT/README.md" "$package_dir/README.md"
  mkdir -p "$package_dir/scripts" "$package_dir/skills/agentctl-portable" "$package_dir/distributions"
  cp \
    "$ROOT/scripts/install.sh" "$ROOT/scripts/uninstall.sh" \
    "$ROOT/scripts/install-supervisor.sh" "$ROOT/scripts/uninstall-supervisor.sh" \
    "$ROOT/scripts/install-systemd-supervisor.sh" "$ROOT/scripts/uninstall-systemd-supervisor.sh" \
    "$package_dir/scripts/"
  cp "$ROOT/skills/agentctl-portable/SKILL.md" "$package_dir/skills/agentctl-portable/SKILL.md"
  cp -R "$ROOT/skills/agentctl-portable/references" "$package_dir/skills/agentctl-portable/references"
  cp "$ROOT/distributions/allowlist.json" "$ROOT/distributions/revision-manifest.json" \
    "$ROOT/distributions/install.sh" "$ROOT/distributions/uninstall.sh" "$ROOT/distributions/status.sh" "$ROOT/distributions/doctor.sh" \
    "$ROOT/distributions/lib.sh" "$package_dir/distributions/"
  if [ -d "$ROOT/distributions/multica" ]; then cp -R "$ROOT/distributions/multica" "$package_dir/distributions/multica"; fi
  if [ -d "$ROOT/docs" ]; then cp -R "$ROOT/docs" "$package_dir/docs"; fi
  if [ -d "$ROOT/schemas" ]; then cp -R "$ROOT/schemas" "$package_dir/schemas"; fi
  cp "$ROOT/LICENSE" "$ROOT/NOTICE" "$package_dir/"

  archive="$OUT_DIR/$package_name"
  "$PYTHON" "$ROOT/scripts/make-archive.py" \
    --source "$package_dir" --output "$archive.tar.gz" \
    --name "$package_name" --epoch "$SOURCE_DATE_EPOCH"
  archive_files="$archive_files $archive.tar.gz"
done

checksum_tmp=$(mktemp "$OUT_DIR/.checksums.XXXXXX")
trap 'rm -rf "$staging" "$checksum_tmp"' EXIT
for artifact in $archive_files; do
  printf '%s  %s\n' "$(sha256_file "$artifact")" "$(basename "$artifact")"
done | sort >"$checksum_tmp"
mv -f "$checksum_tmp" "$OUT_DIR/SHA256SUMS"
printf 'release artifacts written to %s\n' "$OUT_DIR"
