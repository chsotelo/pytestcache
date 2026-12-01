#!/usr/bin/env python3
"""Provision pytestcache compatibility matrix venvs from `uv python list --only-installed`."""

import glob
import json
import os
import re
import shutil
import subprocess
import sys

MATRIX_DIR = os.path.dirname(os.path.abspath(__file__))
UV_PYPI = "/Users/christian/.cache/uv/wheels-v6/pypi"

TARGET_PYTHONS = ["3.9", "3.10", "3.11", "3.12", "3.13", "3.14", "3.15"]

PYTEST_SERIES = [
    ("7.4", "pytest>=7.4,<7.5", (3, 9), "7.4.3"),
    ("8", "pytest>=8,<9", (3, 9), "8.3.3"),
    ("9", "pytest>=9,<10", (3, 10), "9.2.0"),
]

OFFLINE_SPECS = {
    "7.4.3": [
        ("pytest", "7.4.3-py3-none-any"),
        ("pluggy", "1.6.0-py3-none-any"),
        ("iniconfig", "2.3.0-py3-none-any"),
        ("packaging", "26.2-py3-none-any"),
        ("pytest-xdist", "3.8.0-py3-none-any"),
        ("execnet", "2.1.2-py3-none-any"),
    ],
    "8.3.3": [
        ("pytest", "8.3.3-py3-none-any"),
        ("pluggy", "1.6.0-py3-none-any"),
        ("iniconfig", "2.3.0-py3-none-any"),
        ("packaging", "26.2-py3-none-any"),
        ("pytest-xdist", "3.8.0-py3-none-any"),
        ("execnet", "2.1.2-py3-none-any"),
    ],
    "9.2.0": [
        ("pytest", "9.2.0-py3-none-any"),
        ("pluggy", "1.7.0-py3-none-any"),
        ("iniconfig", "2.3.1-py3-none-any"),
        ("packaging", "26.4-py3-none-any"),
        ("pygments", "2.21.0-py3-none-any"),
        ("pytest-xdist", "3.8.0-py3-none-any"),
        ("execnet", "2.1.2-py3-none-any"),
    ],
}


def ver_tuple(v):
    nums = []
    for part in v.split("."):
        m = re.match(r"(\d+)", part)
        if not m:
            break
        nums.append(int(m.group(1)))
    return tuple(nums)


def discover_uv_pythons():
    """Return { '3.11': ('3.11.18', '/path/to/python') } from `uv python list --only-installed`."""
    found = {}
    # Try JSON format first (uv >= 0.5), then fall back to text parsing.
    try:
        raw = subprocess.check_output(
            ["uv", "python", "list", "--only-installed", "--output-format", "json"],
            text=True,
            stderr=subprocess.DEVNULL,
        )
        items = json.loads(raw)
        for item in items:
            if not isinstance(item, dict):
                continue
            ver = str(item.get("version") or "")
            path = str(item.get("path") or "")
            if not ver or not path or not os.path.exists(path):
                continue
            parts = ver.split(".")
            if len(parts) < 2:
                continue
            mm = f"{parts[0]}.{parts[1]}"
            if mm not in TARGET_PYTHONS:
                continue
            prev = found.get(mm)
            if prev is None or ver_tuple(ver) > ver_tuple(prev[0]):
                found[mm] = (ver, path)
        if found:
            return found
    except Exception:
        pass

    raw = subprocess.check_output(["uv", "python", "list", "--only-installed"], text=True)
    for line in raw.splitlines():
        line = line.strip()
        if not line:
            continue
        m = re.search(r"cpython-(\d+\.\d+\.\d+[^\s]*)\s+(\S+)", line)
        if not m:
            continue
        ver, path = m.group(1), m.group(2)
        if not os.path.exists(path):
            continue
        parts = ver.split(".")
        mm = f"{parts[0]}.{parts[1]}"
        if mm not in TARGET_PYTHONS:
            continue
        prev = found.get(mm)
        if prev is None or ver_tuple(ver) > ver_tuple(prev[0]):
            found[mm] = (ver, path)
    return found


def provision_online(py_bin, venv_dir, req):
    subprocess.run(["uv", "venv", "--clear", "--python", py_bin, venv_dir], check=True)
    vpy = os.path.join(venv_dir, "bin", "python")
    subprocess.run(
        ["uv", "pip", "install", "--python", vpy, req, "pytest-xdist"],
        check=True,
    )
    return vpy


def provision_offline(py_ver, py_bin, venv_dir, wheel_ver):
    wheels = OFFLINE_SPECS.get(wheel_ver)
    if not wheels or not os.path.isdir(UV_PYPI):
        raise RuntimeError("offline wheel cache unavailable")
    if os.path.exists(venv_dir):
        shutil.rmtree(venv_dir)
    subprocess.run([py_bin, "-m", "venv", "--without-pip", venv_dir], check=True)
    site_dir = os.path.join(venv_dir, "lib", f"python{py_ver}", "site-packages")
    for pkg, tag in wheels:
        src_dir = os.path.realpath(os.path.join(UV_PYPI, pkg, tag))
        for item in os.listdir(src_dir):
            s = os.path.join(src_dir, item)
            d = os.path.join(site_dir, item)
            if os.path.isdir(s):
                shutil.copytree(s, d, dirs_exist_ok=True)
            else:
                shutil.copy2(s, d)
    vpy = os.path.join(venv_dir, "bin", "python")
    pytest_script = os.path.join(venv_dir, "bin", "pytest")
    with open(pytest_script, "w", encoding="utf-8") as fh:
        fh.write(f"#!{vpy}\nimport sys\nfrom pytest import console_main\nif __name__ == '__main__':\n    sys.exit(console_main())\n")
    os.chmod(pytest_script, 0o755)
    return vpy


def main():
    pythons = discover_uv_pythons()
    offline_only = os.environ.get("PTC_MATRIX_OFFLINE") == "1"
    rows = []

    for py_mm in TARGET_PYTHONS:
        if py_mm not in pythons:
            rows.append((py_mm, "missing", "missing", "missing"))
            continue
        full_ver, py_bin = pythons[py_mm]
        py_tup = ver_tuple(py_mm)
        cells = [f"{py_mm} ({full_ver})"]
        for series, req, min_py, offline_ver in PYTEST_SERIES:
            if py_tup < min_py:
                cells.append(f"N/A (requires Python >= {min_py[0]}.{min_py[1]})")
                continue
            for old in glob.glob(os.path.join(MATRIX_DIR, f"py{py_mm}-pytest{series}*")):
                if os.path.isdir(old):
                    shutil.rmtree(old)
            tmp_venv = os.path.join(MATRIX_DIR, f"py{py_mm}-pytest{series}")
            try:
                if offline_only:
                    vpy = provision_offline(py_mm, py_bin, tmp_venv, offline_ver)
                else:
                    try:
                        vpy = provision_online(py_bin, tmp_venv, req)
                    except Exception:
                        vpy = provision_offline(py_mm, py_bin, tmp_venv, offline_ver)
                pt_ver = subprocess.check_output(
                    [vpy, "-c", "import pytest, xdist; print(pytest.__version__)"],
                    text=True,
                ).strip()
                final_venv = os.path.join(MATRIX_DIR, f"py{py_mm}-pytest{pt_ver}")
                if final_venv != tmp_venv:
                    if os.path.exists(final_venv):
                        shutil.rmtree(final_venv)
                    shutil.move(tmp_venv, final_venv)
                    # Rewrite pytest shebang if offline script wrote tmp_venv path.
                    ps = os.path.join(final_venv, "bin", "pytest")
                    if os.path.exists(ps):
                        vpy_final = os.path.join(final_venv, "bin", "python")
                        with open(ps, "r", encoding="utf-8", errors="ignore") as fh:
                            content = fh.read()
                        if tmp_venv in content:
                            with open(ps, "w", encoding="utf-8") as fh:
                                fh.write(content.replace(tmp_venv, final_venv))
                        _ = vpy_final
                cells.append(f"OK ({pt_ver})")
            except Exception as exc:
                if os.path.exists(tmp_venv):
                    shutil.rmtree(tmp_venv, ignore_errors=True)
                msg = str(exc).splitlines()[0] if str(exc) else type(exc).__name__
                cells.append(f"SKIP ({msg[:48]})")
        rows.append(tuple(cells))

    print("| Python | pytest 7.4.x | pytest 8.x | pytest 9.x |")
    print("| --- | --- | --- | --- |")
    for r in rows:
        print(f"| {r[0]} | {r[1]} | {r[2]} | {r[3]} |")


if __name__ == "__main__":
    main()
