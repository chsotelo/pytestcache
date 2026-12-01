#!/usr/bin/env bash
# Deactivates ptc transparent mode and removes installed files.
#   ./scripts/uninstall.sh                remove integrations, hook, and ptc binary
#   ./scripts/uninstall.sh --keep-binary  remove integrations and hook only
set -euo pipefail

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

keep_binary=0
case "${1:-}" in
  "") ;;
  --keep-binary) keep_binary=1 ;;
  *) echo "usage: $0 [--keep-binary]" >&2; exit 2 ;;
esac

for rc in "$ZSHENV" "$BASHRC"; do
  if [ -f "$rc" ] && grep -qF "$BLOCK_BEGIN" "$rc"; then
    tmp="$(mktemp)"
    cp -p "$rc" "$tmp"
    awk -v b="$BLOCK_BEGIN" -v e="$BLOCK_END" '$0==b{skip=1;next} $0==e{skip=0;next} !skip{print}' "$rc" > "$tmp"
    if [ ! -s "$tmp" ]; then
      rm -f "$tmp" "$rc"
    else
      mv -f "$tmp" "$rc"
    fi
    echo "Removed the ptc block from $rc (open a new shell, or: unset PTC_HOOK_DIR)"
  fi
done

if [ -e "$HOOK_FILE" ] || [ -L "$HOOK_FILE" ]; then
  rm -f "$HOOK_FILE"
  echo "Removed $HOOK_FILE"
fi
rm -rf "$HOOK_DIR/__pycache__"
if [ -d "$HOOK_DIR" ]; then
  rmdir "$HOOK_DIR" 2>/dev/null || true
fi

leftover=""
for rc in "$ZSHENV" "$HOME/.zprofile" "$HOME/.zshrc" "$BASHRC" "$HOME/.bash_profile" "$HOME/.profile"; do
  if [ -f "$rc" ] && { grep -qF "$HOOK_DIR" "$rc" || grep -q 'PTC_HOOK_DIR' "$rc"; }; then
    leftover="$leftover $rc"
  fi
done
if [ -n "$leftover" ]; then
  echo "ptc transparent mode is still referenced in:$leftover" >&2
  echo "Remove those lines, then run this again." >&2
  exit 1
fi

if [ -e "$UNINSTALLER" ] || [ -L "$UNINSTALLER" ]; then
  rm -f "$UNINSTALLER"
  echo "Removed $UNINSTALLER"
fi
if [ -d "$LIB_DIR" ]; then
  rmdir "$LIB_DIR" 2>/dev/null || true
fi

if [ "$keep_binary" -eq 1 ]; then
  exit 0
fi

if [ -e "$PTC_BIN" ] || [ -L "$PTC_BIN" ]; then
  rm -f "$PTC_BIN"
  echo "Removed $PTC_BIN"
fi
