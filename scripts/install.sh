#!/usr/bin/env bash
# Builds and installs ptc, and activates transparent mode machine-wide for zsh and bash:
#   - pytest / py.test / python -m pytest are handed to `ptc pytest` by a small
#     stdlib-only sitecustomize.py hook loaded via PYTHONPATH.
#   ./scripts/install.sh                   build/copy, install and activate (default)
#   ./scripts/install.sh --no-integrations install the ptc binary only
# Check the result at any time with `ptc doctor`.
# Activation is idempotent and reverted by ./scripts/uninstall.sh.
# Turn ptc off for one command or one shell with PTC_DISABLE=1.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
PREFIX_DIR="${PREFIX:-$HOME/.local}"
INSTALL_DIR="$PREFIX_DIR/bin"
PTC_BIN="$INSTALL_DIR/ptc"
LIB_DIR="$PREFIX_DIR/lib/pytestcache"
HOOK_DIR="$LIB_DIR/hook"
HOOK_FILE="$HOOK_DIR/sitecustomize.py"
UNINSTALLER="$LIB_DIR/uninstall.sh"
ZSHENV="${ZDOTDIR:-$HOME}/.zshenv"
BASHRC="$HOME/.bashrc"
BLOCK_BEGIN="# >>> pytestcache (ptc) >>>"
BLOCK_END="# <<< pytestcache (ptc) <<<"

usage() { echo "usage: $0 [--no-integrations]" >&2; exit 2; }

activate=1
case "${1:-}" in
  "") ;;
  --no-integrations) activate=0 ;;
  *) usage ;;
esac
[ "$#" -le 1 ] || usage

# A release archive ships the binary in bin/ptc; a source checkout builds it.
PREBUILT="$REPO_ROOT/bin/ptc"

mkdir -p "$INSTALL_DIR"
tmp_bin="$(mktemp "$INSTALL_DIR/.ptc-new.XXXXXX")"
trap 'rm -f "$tmp_bin"' EXIT
if [ -f "$PREBUILT" ]; then
  cp "$PREBUILT" "$tmp_bin"
  chmod 755 "$tmp_bin"
else
  if [ -n "${PTC_VERSION:-}" ]; then
    VERSION="$PTC_VERSION"
  elif command -v git >/dev/null 2>&1 && VERSION="$(git -C "$REPO_ROOT" describe --always --dirty 2>/dev/null)" && [ -n "$VERSION" ]; then
    :
  else
    VERSION="dev"
  fi
  (cd "$REPO_ROOT" && go build -trimpath -ldflags "-X main.version=${VERSION}" -o "$tmp_bin" ./cmd/ptc)
fi

if ! VERSION_OUT="$("$tmp_bin" version)" || [ -z "$VERSION_OUT" ]; then
  echo "ptc binary self-check failed; nothing installed" >&2
  exit 1
fi
VERSION="${VERSION_OUT#ptc }"
if ! "$tmp_bin" hook-source >/dev/null; then
  echo "ptc hook-source self-check failed; nothing installed" >&2
  exit 1
fi
if command -v python3 >/dev/null 2>&1; then
  if ! "$tmp_bin" hook-source | python3 -c 'import sys; compile(sys.stdin.read(), "<ptc-hook>", "exec")' 2>/dev/null; then
    echo "ptc hook syntax self-check failed; nothing installed" >&2
    exit 1
  fi
fi

mv -f "$tmp_bin" "$PTC_BIN"
trap - EXIT
echo "Installed ptc ${VERSION} to $PTC_BIN"

case ":${PATH:-}:" in
  *":$INSTALL_DIR:"*) ;;
  *) echo "Note: $INSTALL_DIR is not in PATH" ;;
esac

if [ "$activate" -eq 0 ]; then
  echo "Not activated (--no-integrations)."
  exit 0
fi

case "$HOOK_DIR" in
  *:*)
    echo "Cannot activate transparent mode: $HOOK_DIR contains ':', which PYTHONPATH cannot carry." >&2
    exit 1
    ;;
esac

mkdir -p "$HOOK_DIR"
tmp_uninstall="$(mktemp "$LIB_DIR/.uninstall.XXXXXX")"
trap 'rm -f "$tmp_uninstall"' EXIT
cp "$SCRIPT_DIR/uninstall.sh" "$tmp_uninstall"
chmod 755 "$tmp_uninstall"
mv -f "$tmp_uninstall" "$UNINSTALLER"
trap - EXIT

tmp_hook="$(mktemp "$HOOK_DIR/.sitecustomize.XXXXXX")"
trap 'rm -f "$tmp_hook"' EXIT
"$PTC_BIN" hook-source > "$tmp_hook"
chmod 644 "$tmp_hook"
mv -f "$tmp_hook" "$HOOK_FILE"
trap - EXIT

write_env_block() {
  local rc="$1" tmp
  mkdir -p "$(dirname "$rc")"
  tmp="$(mktemp)"
  if [ -f "$rc" ]; then
    cp -p "$rc" "$tmp"
    awk -v b="$BLOCK_BEGIN" -v e="$BLOCK_END" '$0==b{skip=1;next} $0==e{skip=0;next} !skip{print}' "$rc" > "$tmp"
  else
    chmod 644 "$tmp"
  fi
  {
    printf '%s\n' "$BLOCK_BEGIN"
    printf '%s\n' "# Serves pytest runs through ptc. Off: PTC_DISABLE=1. Check: ptc doctor. Remove: $UNINSTALLER"
    printf 'export PTC_HOOK_DIR="%s"\n' "$HOOK_DIR"
    printf '%s\n' 'if [ -r "$PTC_HOOK_DIR/sitecustomize.py" ]; then'
    printf '%s\n' '  case ":${PYTHONPATH:-}:" in'
    printf '%s\n' '    *":$PTC_HOOK_DIR:"*) ;;'
    printf '%s\n' '    *) export PYTHONPATH="$PTC_HOOK_DIR${PYTHONPATH:+:$PYTHONPATH}" ;;'
    printf '%s\n' '  esac'
    printf '%s\n' 'fi'
    printf '%s\n' "$BLOCK_END"
  } >> "$tmp"
  mv -f "$tmp" "$rc"
}

write_env_block "$ZSHENV"
write_env_block "$BASHRC"

echo "Activated transparent mode in $ZSHENV and $BASHRC (open a new shell, then run: ptc doctor)"
