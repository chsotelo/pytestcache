"""pytestcache (ptc) transparent mode hook — stdlib only, Python 3.0+ syntax.

Installed outside any repository at <prefix>/lib/pytestcache/hook/sitecustomize.py
and loaded via PYTHONPATH. Hands real pytest CLI invocations over to `ptc pytest`
and stays silent and inert for everything else.
"""

import os
import sys

_SELF_FILE = os.path.abspath(__file__)
_SELF_DIR = os.path.dirname(_SELF_FILE)
_SELF_REAL_DIR = os.path.realpath(_SELF_DIR)

_SIMPLE_BOOL_FLAGS = frozenset([
    "-q",
    "--quiet",
    "-qq",
    "-v",
    "--verbose",
    "-vv",
    "-x",
    "--exitfirst",
    "-s",
    "--no-header",
    "--strict-markers",
    "--strict-config",
])

_EQ_OR_NEXT_FLAGS = frozenset([
    "--tb",
    "--color",
    "--import-mode",
    "--durations",
    "--durations-min",
    "--junit-xml",
    "--junitxml",
    "--timeout",
])

_TIMEOUT_METHOD_FLAGS = frozenset(["--timeout-method", "--timeout_method"])

_SUPPORTED_DIST = frozenset(["loadfile", "load", "loadscope"])


def _chain_sitecustomize():
    try:
        import importlib.machinery
        import importlib.util
    except Exception:
        return
    search = []
    for entry in sys.path:
        try:
            target = entry if entry else "."
            if os.path.realpath(target) == _SELF_REAL_DIR:
                continue
        except OSError:
            continue
        search.append(entry)
    try:
        spec = importlib.machinery.PathFinder.find_spec("sitecustomize", search)
        if spec is None or spec.loader is None:
            return
        mod = importlib.util.module_from_spec(spec)
        sys.modules["sitecustomize"] = mod
        spec.loader.exec_module(mod)
    except Exception:
        pass


def _is_truthy(val):
    return bool(val) and val != "0"


def _env_int_flag(name):
    val = os.environ.get(name, "")
    if not val:
        return 0
    if all("0" <= c <= "9" for c in val):
        if len(val) > 9:
            return 0
        return int(val)
    return 1


def _has_python_flags_via_sys_flags():
    try:
        flags = sys.flags
        for attr in (
            "bytes_warning",
            "quiet",
            "no_site",
            "ignore_environment",
            "isolated",
            "inspect",
            "interactive",
        ):
            if getattr(flags, attr, 0):
                return True

        # Any -X option (including -X utf8, -X utf8=0, -X dev) populates sys._xoptions;
        # env vars (PYTHONUTF8, PYTHONDEVMODE) and C/POSIX locale do not.
        if getattr(sys, "_xoptions", None):
            return True

        if getattr(flags, "debug", 0) > _env_int_flag("PYTHONDEBUG"):
            return True
        if getattr(flags, "optimize", 0) > _env_int_flag("PYTHONOPTIMIZE"):
            return True
        if getattr(flags, "verbose", 0) > _env_int_flag("PYTHONVERBOSE"):
            return True
        if getattr(flags, "dont_write_bytecode", 0) > (1 if _env_int_flag("PYTHONDONTWRITEBYTECODE") else 0):
            return True
        if getattr(flags, "no_user_site", 0) > (1 if _env_int_flag("PYTHONNOUSERSITE") else 0):
            return True

        dev_mode = bool(getattr(flags, "dev_mode", False))
        if dev_mode and not os.environ.get("PYTHONDEVMODE", ""):
            return True

        expected_warnings = []
        if dev_mode:
            expected_warnings.append("default")
        for w in os.environ.get("PYTHONWARNINGS", "").split(","):
            if w and w not in expected_warnings:
                expected_warnings.append(w)
        if list(getattr(sys, "warnoptions", [])) != expected_warnings:
            return True

        # utf8_mode can be enabled by PYTHONUTF8=1 or PEP 540 C/POSIX locale;
        # CLI -X utf8[=0|1] is already caught via sys._xoptions above.
        return False
    except Exception:
        return True


def _find_ptc_bin():
    env_bin = os.environ.get("PTC_BIN", "")
    if env_bin:
        if os.path.isfile(env_bin) and os.access(env_bin, os.X_OK):
            return env_bin
        return ""
    for base in (_SELF_DIR, _SELF_REAL_DIR):
        prefix = os.path.dirname(os.path.dirname(os.path.dirname(base)))
        cand = os.path.join(prefix, "bin", "ptc")
        if os.path.isfile(cand) and os.access(cand, os.X_OK):
            return cand
    return ""


def _resolve_pytest_console_script(argv0):
    if not argv0:
        return ""
    base = os.path.basename(argv0)
    if base.endswith("-script.pyw"):
        base = base[:-11]
    elif base.endswith(".exe"):
        base = base[:-4]
    if base not in ("pytest", "py.test"):
        return ""
    path = argv0
    if not os.path.isfile(path):
        try:
            import shutil
            resolved = shutil.which(argv0)
            if resolved:
                path = resolved
        except Exception:
            return ""
    if not os.path.isfile(path):
        return ""
    try:
        with open(path, "rb") as fh:
            head = fh.read(1024)
        if head.startswith(b"#!"):
            nl = head.find(b"\n")
            head = head[nl + 1:] if nl >= 0 else b""
        if b"pytest" not in head:
            return ""
        return os.path.abspath(path)
    except OSError:
        return ""


def _is_pytest_console_script(argv0):
    return bool(_resolve_pytest_console_script(argv0))


def _has_module_spec(mod_name):
    try:
        import importlib.util
        return importlib.util.find_spec(mod_name) is not None
    except Exception:
        return False


def _take_flag_value(args, i, eq_val, has_eq):
    if has_eq:
        return eq_val, i, eq_val != ""
    if i + 1 >= len(args):
        return "", i, False
    return args[i + 1], i + 1, True


def _take_short_or_eq_value(args, i, flag, eq_val, has_eq):
    if has_eq:
        return eq_val, i, eq_val != ""
    arg = args[i]
    if len(arg) > len(flag) and arg.startswith(flag):
        return arg[len(flag):], i, True
    if i + 1 >= len(args):
        return "", i, False
    return args[i + 1], i + 1, True


def _is_valid_workers_value(val):
    if val in ("auto", "logical"):
        return True
    return bool(val) and all("0" <= c <= "9" for c in val)


def _split_addopts(raw):
    if not raw or not raw.strip():
        return [], True
    import shlex
    try:
        return shlex.split(raw, comments=True), True
    except ValueError:
        return [], False


def _args_supported(args):
    xdist_checked = [False]
    xdist_ok = [False]

    def _has_xdist():
        if not xdist_checked[0]:
            xdist_checked[0] = True
            xdist_ok[0] = _has_module_spec("xdist")
        return xdist_ok[0]

    timeout_checked = [False]
    timeout_ok = [False]

    def _has_timeout():
        if not timeout_checked[0]:
            timeout_checked[0] = True
            timeout_ok[0] = _has_module_spec("pytest_timeout")
        return timeout_ok[0]

    i = 0
    n = len(args)
    while i < n:
        arg = args[i]
        if arg == "--":
            for pos in args[i + 1:]:
                if "::" in pos:
                    return False
            return True
        if not arg.startswith("-") or arg == "-":
            if "::" in arg:
                return False
            i += 1
            continue

        if arg in _SIMPLE_BOOL_FLAGS:
            i += 1
            continue

        if "=" in arg:
            name, eq_val = arg.split("=", 1)
            has_eq = True
        else:
            name, eq_val = arg, ""
            has_eq = False

        if name in _EQ_OR_NEXT_FLAGS:
            _, next_i, ok = _take_flag_value(args, i, eq_val, has_eq)
            if not ok:
                return False
            i = next_i + 1
            continue

        if name == "-m" or (arg.startswith("-m") and not has_eq and len(arg) > 2):
            _, next_i, ok = _take_short_or_eq_value(args, i, "-m", eq_val, has_eq)
            if not ok:
                return False
            i = next_i + 1
            continue

        if name == "-r" or (arg.startswith("-r") and not has_eq and len(arg) > 2):
            _, next_i, ok = _take_short_or_eq_value(args, i, "-r", eq_val, has_eq)
            if not ok:
                return False
            i = next_i + 1
            continue

        if name == "-p" or (arg.startswith("-p") and not has_eq and len(arg) > 2):
            val, next_i, ok = _take_short_or_eq_value(args, i, "-p", eq_val, has_eq)
            if not ok:
                return False
            if not (val.startswith("no:") and len(val) > 3):
                return False
            i = next_i + 1
            continue

        if name == "-n" or name == "--numprocesses" or (arg.startswith("-n") and not has_eq and len(arg) > 2):
            prefix = "--numprocesses" if name == "--numprocesses" else "-n"
            val, next_i, ok = _take_short_or_eq_value(args, i, prefix, eq_val, has_eq)
            if not ok or not _is_valid_workers_value(val) or not _has_xdist():
                return False
            i = next_i + 1
            continue

        if name == "--timeout":
            val, next_i, ok = _take_flag_value(args, i, eq_val, has_eq)
            if not ok or not val.isdigit() or not _has_timeout():
                return False
            i = next_i + 1
            continue

        if name in _TIMEOUT_METHOD_FLAGS:
            val, next_i, ok = _take_flag_value(args, i, eq_val, has_eq)
            if not ok or val not in ("signal", "thread") or not _has_timeout():
                return False
            i = next_i + 1
            continue

        if name == "--dist":
            val, next_i, ok = _take_flag_value(args, i, eq_val, has_eq)
            if not ok or val not in _SUPPORTED_DIST or not _has_xdist():
                return False
            i = next_i + 1
            continue

        return False
    return True


def _maybe_exec_ptc(pytest_args, form="module", script_path=""):
    if _is_truthy(os.environ.get("PTC_DISABLE", "")):
        return False
    if _is_truthy(os.environ.get("PTC_HOOK_ACTIVE", "")):
        return False
    if "PYTEST_XDIST_WORKER" in os.environ or "PYTEST_CURRENT_TEST" in os.environ:
        return False

    addopts_raw = os.environ.get("PYTEST_ADDOPTS", "")
    addopts_tokens, addopts_ok = _split_addopts(addopts_raw)
    if not addopts_ok:
        return False
    if not _args_supported(addopts_tokens) or not _args_supported(pytest_args):
        return False

    ptc_bin = _find_ptc_bin()
    if not ptc_bin:
        return False

    if not os.environ.get("PTC_HOOK_DIR"):
        os.environ["PTC_HOOK_DIR"] = _SELF_DIR
    if sys.executable:
        os.environ["PTC_PYTHON"] = sys.executable
    os.environ["PTC_INVOKED_BY"] = "hook"
    os.environ["PTC_INVOKED_FORM"] = form
    if script_path:
        os.environ["PTC_SCRIPT"] = script_path
    else:
        os.environ.pop("PTC_SCRIPT", None)

    try:
        os.execv(ptc_bin, ["ptc", "pytest"] + list(pytest_args))
    except OSError:
        return False
    return True


def _detect_and_run():
    if sys.version_info[:2] < (3, 9):
        return False
    if _is_truthy(os.environ.get("PTC_DISABLE", "")) or _is_truthy(os.environ.get("PTC_HOOK_ACTIVE", "")):
        return False
    if "PYTEST_XDIST_WORKER" in os.environ or "PYTEST_CURRENT_TEST" in os.environ:
        return False
    if not sys.argv:
        return False

    orig = getattr(sys, "orig_argv", None)
    argv0 = sys.argv[0]

    # Case 1: console script `pytest` / `py.test`
    script_path = _resolve_pytest_console_script(argv0)
    if script_path:
        if orig is not None:
            if len(orig) < 2 or orig[1] != argv0:
                return False
        elif _has_python_flags_via_sys_flags():
            return False
        _maybe_exec_ptc(sys.argv[1:], form="script", script_path=script_path)
        return False

    # Case 2: `python -m pytest` (Python 3.10+ via sys.orig_argv)
    if orig is not None:
        if len(orig) >= 3 and orig[1] == "-m" and orig[2] in ("pytest", "pytest.__main__"):
            if _has_module_spec("pytest"):
                _maybe_exec_ptc(orig[3:], form="module")
        elif len(orig) >= 2 and orig[1] in ("-mpytest", "-mpytest.__main__"):
            if _has_module_spec("pytest"):
                _maybe_exec_ptc(orig[2:], form="module")
        return False

    # Case 3: `python -m pytest` (Python 3.9 without sys.orig_argv)
    if argv0 == "-m" and not _has_python_flags_via_sys_flags():
        try:
            import runpy
        except Exception:
            return False
        orig_run = getattr(runpy, "_run_module_as_main", None)
        if orig_run is None:
            return False

        def _ptc_run_module(mod_name, alter_argv=True):
            runpy._run_module_as_main = orig_run
            if alter_argv and mod_name in ("pytest", "pytest.__main__"):
                if _has_module_spec("pytest"):
                    _maybe_exec_ptc(sys.argv[1:], form="module")
            # Defer chaining until we know this -m invocation is not handing over
            # to ptc, so a downstream sitecustomize.py never runs pre-exec and again post-exec.
            _chain_sitecustomize()
            return orig_run(mod_name, alter_argv)

        runpy._run_module_as_main = _ptc_run_module
        return True
    return False


_deferred_chain = False
try:
    _deferred_chain = bool(_detect_and_run())
except Exception:
    pass

if not _deferred_chain:
    _chain_sitecustomize()
