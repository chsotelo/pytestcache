#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
MATRIX_DIR="$ROOT_DIR/research/matrix"
NON_SOCKET_RE='zygote_process_isolation|zygote_failing_file_first|child_os_exit|errors_reported|output_only|short_test_summary|terminal_summary|env_enumeration|incremental_discovery|parallel_discovery_verify|lookup_index|output_parity|per_function_deps|changed_selects'

FILTER_FLAG=""
if [[ "${PTC_MATRIX_INCLUDE_SOCKETS:-0}" != "1" ]]; then
  FILTER_FLAG="$NON_SOCKET_RE"
fi

# Discover installed Python minor versions via `uv python list --only-installed` when available.
INSTALLED_PYTHONS=""
if command -v uv >/dev/null 2>&1; then
  INSTALLED_PYTHONS="$(uv python list --only-installed 2>/dev/null | sed -nE 's/.*cpython-([0-9]+\.[0-9]+)\..*/\1/p' | sort -uV || true)"
fi

TARGET_PYTHONS=(3.9 3.10 3.11 3.12 3.13 3.14 3.15)
SERIES=(7.4 8 9)

cd "$ROOT_DIR"
PTC_BIN="$(mktemp "${TMPDIR:-/tmp}/ptc-matrix-bin.XXXXXX")"
trap 'rm -f "$PTC_BIN"' EXIT
go build -o "$PTC_BIN" ./cmd/ptc

TABLE_ROWS=()

for py in "${TARGET_PYTHONS[@]}"; do
  py_minor="${py#3.}"
  if (( py_minor >= 12 )); then
    granularity="Per-function (sys.monitoring)"
  else
    granularity="Per-function (AST probes)"
  fi

  py_present="yes"
  if [[ -n "$INSTALLED_PYTHONS" ]] && ! grep -qx "$py" <<< "$INSTALLED_PYTHONS"; then
    py_present="no"
  fi

  row_cells=("$py")
  for s in "${SERIES[@]}"; do
    if [[ "$py" == "3.9" && "$s" == "9" ]]; then
      row_cells+=("N/A (pytest 9 requires >=3.10)")
      continue
    fi
    venv=""
    for cand in "$MATRIX_DIR"/py"${py}"-pytest"${s}".*; do
      if [[ -d "$cand" && -x "$cand/bin/python" ]]; then
        venv="$cand"
        break
      fi
    done
    if [[ -z "$venv" ]]; then
      if [[ "$py_present" == "no" ]]; then
        row_cells+=("Not installed")
      else
        row_cells+=("Not provisioned")
      fi
      continue
    fi

    name="$(basename "$venv")"
    pt_ver="${name#py${py}-pytest}"
    echo "=== Running e2e matrix cell: $name ==="
    t0=$(date +%s)
    if [[ -n "$FILTER_FLAG" ]]; then
      set +e
      PTC_E2E_VENV="$venv" go test -count=1 -run "TestEndToEndPytestCache/($FILTER_FLAG)" ./cmd/ptc
      rc=$?
      set -e
    else
      set +e
      PTC_E2E_VENV="$venv" go test -count=1 -run "TestEndToEndPytestCache" ./cmd/ptc
      rc=$?
      set -e
    fi
    dt=$(( $(date +%s) - t0 ))
    if [[ "$rc" -eq 0 ]]; then
      row_cells+=("Pass ($pt_ver, ${dt}s)")
    else
      row_cells+=("FAIL ($pt_ver, exit $rc)")
    fi
  done
  row_cells+=("$granularity")
  TABLE_ROWS+=("| ${row_cells[0]} | ${row_cells[1]} | ${row_cells[2]} | ${row_cells[3]} | ${row_cells[4]} |")
done

echo ""
echo "| Python | pytest 7.4.x | pytest 8.x | pytest 9.x | Dep granularity |"
echo "| --- | --- | --- | --- | --- |"
for row in "${TABLE_ROWS[@]}"; do
  echo "$row"
done
