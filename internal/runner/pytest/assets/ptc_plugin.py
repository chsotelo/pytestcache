"""pytestcache (ptc) pytest plugin — stdlib only, Python 3.9+.

Loaded transiently via PYTHONPATH and `-p ptc_plugin`; never installed into the venv.
"""
import ast
import contextlib
import errno
import gc
import hashlib
import importlib.machinery
import importlib.util
import ipaddress
import json
import os
import select
import shutil
import socket
import stat
import sys
import tempfile
import threading
import time
import types
import weakref

# Raw socket module. Probe sockets are created through it so a probe does not
# re-enter the audit hook or the socket.connect wrapper installed below.
try:
    import _socket as _raw_socket
except ImportError:  # pragma: no cover - CPython always has _socket
    _raw_socket = socket

import pytest

_RAW_ENVIRON_DATA = os.environ._data
_ORIG_ENVIRON_GETITEM = os._Environ.__getitem__
_ORIG_ENVIRON_CONTAINS = os._Environ.__contains__
_ORIG_ENVIRON_ITER = os._Environ.__iter__
_ENV_NAMES_KEY = "ptc:env-names"


def _raw_env(key, default=""):
    if not _HOOKS_INSTALLED:
        return os.environ.get(key, default)
    try:
        return _ORIG_ENVIRON_GETITEM(os.environ, key)
    except KeyError:
        return default


_HOOKS_INSTALLED = False

_MODE = os.environ.get("PTC_MODE", "shared")
_RECORD_DIR = os.environ.get("PTC_RECORD_DIR", "")
_REPO_ROOT = os.path.realpath(os.environ.get("PTC_REPO_ROOT", os.getcwd()))
_PROJECT_ROOT = os.path.realpath(os.environ.get("PTC_PROJECT_ROOT", os.getcwd()))
_RUNTIME_DIR = os.path.realpath(os.environ.get("PTC_RUNTIME_DIR", "")) if os.environ.get("PTC_RUNTIME_DIR") else ""
_FILES_FILE = os.environ.get("PTC_FILES_FILE", "")
_JOBS = int(os.environ.get("PTC_JOBS", "1") or "1")
_TMP_BASES_ENV = os.environ.get("PTC_TMP_BASES", "")
_PLUGIN_PATH = os.path.realpath(__file__)

_IGNORED_PREFIXES = []
for _p in [tempfile.gettempdir(), _RUNTIME_DIR, _RECORD_DIR] + (_TMP_BASES_ENV.split(os.pathsep) if _TMP_BASES_ENV else []):
    if _p:
        _IGNORED_PREFIXES.append(os.path.realpath(_p))

_IGNORED_DIR_SEGMENTS = ("/__pycache__/", "/.pytest_cache/", "/.git/", "/.venv/", "/venv/", "/site-packages/")
_IGNORED_ENV_KEYS = frozenset({
    "_",
    "PYTEST_CURRENT_TEST",
    "PYTEST_XDIST_WORKER",
    "PYTEST_DEBUG_TEMPROOT",
    "PTC_DISABLE",
    "PTC_VERBOSE",
    "PTC_MODE",
    "PTC_FILES_FILE",
    "PTC_JOBS",
    "PTC_RECORD_DIR",
    "PTC_REPO_ROOT",
    "PTC_PROJECT_ROOT",
    "PTC_RUNTIME_DIR",
    "PTC_TMP_BASES",
    "PTC_CACHED_REPORTS_FILE",
    "PTC_REPORT_ONLY",
    "PTC_JUNIT_XML",
    "PTC_REVALIDATE_SEED",
    "PTC_INVOKED_BY",
    "PTC_INVOKED_FORM",
    "PTC_SCRIPT",
    "PTC_HOOK_ACTIVE",
    "PTC_HOOK_DIR",
    "PTC_PYTHON",
    "PTC_BIN",
    "PTC_CLOSED_PORT",
    "PTC_DISCOVERY_TRACE",
    "PTC_RESTART_PER_FILE",
    "PTC_DISCOVER_MODE",
    "PTC_DISCOVER_ROLE",
    "PTC_DISCOVER_PATHS_OUT",
    "PTC_DISCOVER_OUT",
    "PTC_DISCOVER_JOBS",
    "PTC_DISCOVER_FLAGS",
    "PTC_PROBE_DEPS",
    "PTC_FUSED_IN_FD",
    "PTC_FUSED_OUT_FD",
})

_IN_HOOK = threading.local()
_INTERNAL_FORK = [False]
_IS_CHILD = [False]
_SHARED_FALLBACK = [False]
_CACHED_FED = [False]
_CHILD_FILE = [None]
_CHILD_T0 = [0.0]
_CHILD_REPORTS = []

_CTX = {}
_CTX_LOCK = threading.Lock()
# Process-wide. Audit events on executor threads, the event loop, and threads
# the test starts must still be attributed to the file the main thread is running.
_CURRENT_FILE = [None]
_CURRENT_NODEID = [None]
_COLLECT_STACK = []
_LAST_RUN_FILE = [None]
_FILE_TESTS = {}           # realpath -> {nodeid: outcome}
_FILE_TEST_REASONS = {}    # realpath -> {nodeid: reason}
_FILE_TEST_LOCATIONS = {}  # realpath -> {nodeid: {"path": str, "lineno": int}}
_FILE_ERRORS = {}          # realpath -> set of error keys (setup/teardown/collect)
_FILE_DURATIONS = {}      # realpath -> float seconds
_FILE_T0 = {}             # realpath -> float perf_counter
_EXPECTED_BY_FILE = {}    # realpath -> [nodeid, ...]
_COLLECT_ERRORS = set()   # realpaths with failed CollectReport
_COLLECT_SKIPPED = set()  # realpaths with skipped CollectReport
_FILE_WARNINGS = {}       # realpath -> [warning_dict, ...]
_SHARED_SESSION_WARNINGS = []
_CHILD_WARNINGS = []
_CHILD_PRE_SF_WARN_COUNT = [0]
_CHILD_WRITTEN_WARN_COUNT = [0]
_CHILD_RAW_STDOUT = [""]
_PENDING_CHILD_CONFIG_WARNINGS = []
_PARENT_POSTFORK_CONFIG_WARNINGS = []
_IN_PARENT_POSTFORK = [False]
_CHUNK_WARNINGS = []
_FUSED_EXIT_CODE = [None]
_CACHED_REPORTS_FILE_OVERRIDE = [""]
_FUSED_REPORT_ONLY = [False]

_STATIC_ONLY = False
_PROBE_MODE = (sys.version_info < (3, 12)) or (os.environ.get("PTC_PROBE_DEPS") == "1")
_MON = None
_MON_TOOL = None
_CODE_CACHE = {}
_PROBE_HITS = bytearray()
_PROBE_TABLE = []            # list of (relpath, def_line, qualname)
_PROBE_LOCK = threading.Lock()
_INSTRUMENTED_FILES = set()  # repo-relative slash paths
_KNOWN_TEST_FILES = set()    # realpaths of known test files
_PROBE_FINDER = None
# (directory, filename) -> (realpath, is_repo). PY_START sees the same
# directory for every function of a module, so realpath runs once per
# directory plus filename, not once per code object.
_FN_DIR_CACHE = {}
# code object -> "pytest" | "repo" | "other". realpath runs once per distinct code object.
_CALLER_CLASS = {}
# raw path string -> (realpath, is_repo). The audit hook sees the same paths again and again.
_PATH_CLASS = {}

# (st_dev, st_ino) of connected sockets open when this plugin was imported.
# A harness passes stdin as an AF_UNIX socket; pytest's fd capture then
# os.dup(0)s it onto a new fd number. A dup shares the inode, so the identity
# is the inode, not the fd. xdist workers inherit those sockets too, so they
# are not a reason to give up the zygote. A socket opened later still is.
_INHERITED_SOCKET_IDS = set()
# On macOS, fstat() on AF_INET/AF_INET6 sockets returns (st_dev=0, st_ino=0).
# Track such inherited sockets by fd (and by peer key for fds 0..2 that pytest
# may dup) so (0, 0) never hides newly opened AF_INET sockets.
_INHERITED_ZERO_INO_FDS = set()
_INHERITED_ZERO_INO_PEERS = set()


def _enter_hook():
    if getattr(_IN_HOOK, "active", False):
        return False
    _IN_HOOK.active = True
    return True


def _leave_hook():
    _IN_HOOK.active = False


def _current_file():
    return _CURRENT_FILE[0]


def _current_nodeid():
    return _CURRENT_NODEID[0] or ""


_MAX_EVIDENCE = 10
_MAX_SUBPROC_ARGS = 5
_MAX_STR_LEN = 200


_SUBPROC_DIR = os.path.join(_RECORD_DIR, "subproc") if _RECORD_DIR else ""
_SESSION_PY_REALPATHS = set()
if sys.executable:
    _SESSION_PY_REALPATHS.add(os.path.realpath(sys.executable))
_py_exe_dir = os.path.dirname(os.path.abspath(sys.executable)) if sys.executable else ""
if _py_exe_dir:
    for _py_cand_name in ("python", "python3", "python%d.%d" % sys.version_info[:2]):
        _py_cand = os.path.join(_py_exe_dir, _py_cand_name)
        if os.path.exists(_py_cand):
            _SESSION_PY_REALPATHS.add(os.path.realpath(_py_cand))


def _sync_subproc_ignored_prefixes():
    if _SUBPROC_DIR:
        os.environ["PTC_SUBPROC_IGNORED_PREFIXES"] = os.pathsep.join(_IGNORED_PREFIXES)


def _sync_subproc_file_env(path, nodeid=None):
    if not _SUBPROC_DIR:
        return
    active = path or _CHILD_FILE[0]
    if active:
        os.environ["PTC_SUBPROC_ACTIVE"] = "1"
        os.environ["PTC_SUBPROC_FILE"] = _rel_repo(active)
        os.environ["PTC_SUBPROC_SLUG"] = _slug(active)
        nid = nodeid if nodeid is not None else _current_nodeid()
        if nid:
            os.environ["PTC_SUBPROC_NODEID"] = nid
        else:
            os.environ.pop("PTC_SUBPROC_NODEID", None)
    else:
        os.environ.pop("PTC_SUBPROC_ACTIVE", None)
        os.environ.pop("PTC_SUBPROC_FILE", None)
        os.environ.pop("PTC_SUBPROC_SLUG", None)
        os.environ.pop("PTC_SUBPROC_NODEID", None)


def _setup_subproc_env():
    if not _SUBPROC_DIR:
        return
    os.environ["PTC_SUBPROC_DIR"] = _SUBPROC_DIR
    os.environ["PTC_SUBPROC_PY_REALS"] = os.pathsep.join(sorted(_SESSION_PY_REALPATHS))
    _sync_subproc_ignored_prefixes()
    boot_dir = os.path.join(os.path.dirname(_PLUGIN_PATH), "subproc_boot")
    if os.path.isfile(os.path.join(boot_dir, "sitecustomize.py")):
        cur_pp = _raw_env("PYTHONPATH", "")
        parts = [p for p in cur_pp.split(os.pathsep) if p] if cur_pp else []
        real_boot = os.path.realpath(boot_dir)
        if not parts or os.path.realpath(parts[0]) != real_boot:
            filtered = [p for p in parts if os.path.realpath(p) != real_boot]
            os.environ["PYTHONPATH"] = os.pathsep.join([boot_dir] + filtered)


def _is_session_python(executable, env_arg=None):
    exe = _to_path_str(executable)
    if not exe:
        return False
    if os.path.sep in exe or (os.altsep and os.altsep in exe):
        resolved = os.path.realpath(exe)
    else:
        search_path = None
        if isinstance(env_arg, dict):
            search_path = env_arg.get("PATH") or env_arg.get(b"PATH")
            if isinstance(search_path, bytes):
                search_path = os.fsdecode(search_path)
        found = shutil.which(exe, path=search_path)
        if not found:
            return False
        resolved = os.path.realpath(found)
    return resolved in _SESSION_PY_REALPATHS


def _set_current_file(path, nodeid=None):
    prev = _CURRENT_FILE[0]
    if _PROBE_MODE and prev != path:
        _flush_probes(prev or _CHILD_FILE[0] or "<session>")
    _CURRENT_FILE[0] = path
    _CURRENT_NODEID[0] = nodeid if path else None
    _sync_subproc_file_env(path, _CURRENT_NODEID[0])
    if path:
        _flush_pending_unresolved(path)


def _ctx_key():
    return _current_file() or _CHILD_FILE[0] or "<session>"


def _new_ctx_entry():
    return {
        "reads": set(),
        "outputs": set(),
        "env_reads": set(),
        "uncacheable": set(),
        "collection_imports": set(),
        "executed_funcs": set(),
        "python_spawns": 0,
        "subproc_imports": set(),
        "evidence": [],
        "evidence_seen": set(),
        "loopback_events": [],
        "loopback_ev_seen": set(),
        "bound_ports": set(),
        "bound_unix": set(),
        "pending_binds": [],
        "python_spawn_ev": [],
        "reconciled": False,
        "probed": False,
    }


def _get_ctx(key=None):
    if key is None:
        key = _ctx_key()
    with _CTX_LOCK:
        entry = _CTX.get(key)
        if entry is None:
            entry = _new_ctx_entry()
            _CTX[key] = entry
        return entry


def _snapshot_ctx(key):
    with _CTX_LOCK:
        entry = _CTX.get(key)
        if not entry:
            return {}
        out = {}
        for k, v in entry.items():
            if isinstance(v, set):
                out[k] = set(v)
            elif isinstance(v, list):
                out[k] = [dict(x) if isinstance(x, dict) else x for x in v]
            elif isinstance(v, tuple):
                out[k] = tuple(v)
            else:
                out[k] = v
        return out


def _is_under(path, prefix):
    return path == prefix or path.startswith(prefix + os.sep)


def _is_ignored_path(abs_path):
    if abs_path == _PLUGIN_PATH:
        return True
    for pref in _IGNORED_PREFIXES:
        if pref and not _is_under(_REPO_ROOT, pref) and _is_under(abs_path, pref):
            return True
    slash = "/" + abs_path.replace(os.sep, "/") + "/"
    for seg in _IGNORED_DIR_SEGMENTS:
        if seg in slash:
            return True
    if abs_path.endswith((".pyc", ".pyo")):
        return True
    return False


def _is_repo_path(abs_path):
    return _is_under(abs_path, _REPO_ROOT) and not _is_ignored_path(abs_path)


def _rel_repo(abs_path):
    return os.path.relpath(abs_path, _REPO_ROOT).replace(os.sep, "/")


def _to_path_str(val):
    if val is None or isinstance(val, int):
        return None
    try:
        p = os.fspath(val)
    except TypeError:
        return None
    if isinstance(p, bytes):
        try:
            p = os.fsdecode(p)
        except Exception:
            return None
    if not isinstance(p, str) or not p:
        return None
    return p


def _is_write_open(mode, flags):
    if isinstance(mode, str) and any(c in mode for c in ("w", "a", "x", "+")):
        return True
    if isinstance(flags, int):
        write_mask = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_TRUNC | os.O_APPEND
        if flags & write_mask:
            return True
    return False


def _classify_code(code):
    """"pytest" stops the walk; "repo" means user code; "other" keeps walking.

    Keyed by the code object, so a repeated frame is one dict lookup: no
    filename normalize, no realpath. "<...>" frames and empty names stay
    "other" without a stat. importlib is not a class here; the loader walk
    checks that substring itself.
    """
    kind = _CALLER_CLASS.get(code)
    if kind is not None:
        return kind
    fn = code.co_filename.replace("\\", "/")
    if "/_pytest/" in fn or "/pluggy/" in fn or "/xdist/" in fn or "/execnet/" in fn:
        kind = "pytest"
    elif fn and not fn.startswith("<") and _is_repo_path(os.path.realpath(fn)):
        kind = "repo"
    else:
        kind = "other"
    _CALLER_CLASS[code] = kind
    return kind


def _frame_stops_walk(code, loader):
    """Return True/False when this frame decides the caller, else None to keep walking.

    loader=True is the listdir/scandir path: importlib counts as internal too.
    That check is a substring, so it stays outside the memo.
    """
    if loader and "importlib" in code.co_filename.replace("\\", "/"):
        return True
    kind = _classify_code(code)
    if kind == "pytest":
        return True
    if kind == "repo":
        return False
    return None


def _is_stdlib_loader_caller():
    try:
        frame = sys._getframe(2)
    except (ValueError, AttributeError):
        return False
    while frame is not None:
        decided = _frame_stops_walk(frame.f_code, True)
        if decided is not None:
            return decided
        frame = frame.f_back
    return False


def _is_pytest_internal_caller():
    try:
        frame = sys._getframe(2)
    except (ValueError, AttributeError):
        return False
    while frame is not None:
        decided = _frame_stops_walk(frame.f_code, False)
        if decided is not None:
            return decided
        frame = frame.f_back
    return False


def _classify_path(path_str):
    """Return (realpath, is_repo) for an audit-hook path, memoized on the raw string."""
    hit = _PATH_CLASS.get(path_str)
    if hit is not None:
        return hit
    abs_path = os.path.realpath(path_str)
    hit = (abs_path, _is_repo_path(abs_path))
    _PATH_CLASS[path_str] = hit
    return hit


_AF_UNIX = getattr(socket, "AF_UNIX", None)
_NAME_RESOLUTION_EVENTS = frozenset({
    "socket.getaddrinfo",
    "socket.gethostbyname",
    "socket.gethostbyaddr",
})
# EAI_NONAME is the failure a name that does not exist produces. EAI_NODATA
# is the same class where the platform defines it. Anything else (EAI_AGAIN,
# a timeout) is not a stable negative input.
_EAI_NONAME = getattr(socket, "EAI_NONAME", None)
_EAI_NODATA = getattr(socket, "EAI_NODATA", None)
_UNRESOLVED_PREFIX = "unresolved:"
_GETADDRINFO_REASON = "socket.getaddrinfo"
_SOCKET_ADDR_EVENTS = frozenset({
    "socket.bind",
    "socket.sendto",
    "socket.sendmsg",
})


_UNSPECIFIED_CONNECT_PLATFORM_OK = (sys.platform == "darwin" or sys.platform.startswith("linux"))
_SOCK_TYPE_MASK = ~(getattr(socket, "SOCK_NONBLOCK", 0) | getattr(socket, "SOCK_CLOEXEC", 0))


def _normalize_host_str(host):
    if isinstance(host, bytes):
        try:
            host = host.decode("ascii")
        except UnicodeDecodeError:
            return None
    if not isinstance(host, str):
        return None
    h = host.strip()
    if not h:
        return None
    if h.endswith("."):
        h = h[:-1]
    return h or None


def _is_loopback_host(host):
    h = _normalize_host_str(host)
    if not h:
        return False
    if h.lower() == "localhost":
        return True
    try:
        ip = ipaddress.ip_address(h)
    except ValueError:
        return False
    if ip.is_loopback:
        return True
    mapped = getattr(ip, "ipv4_mapped", None)
    return mapped is not None and mapped.is_loopback


def _is_unspecified_host(host):
    h = _normalize_host_str(host)
    if not h or "%" in h:
        return False
    try:
        ip = ipaddress.ip_address(h)
    except ValueError:
        return False
    if ip.is_unspecified:
        return True
    mapped = getattr(ip, "ipv4_mapped", None)
    return mapped is not None and mapped.is_unspecified


def _is_stream_socket(sock):
    try:
        stype = getattr(sock, "type", None)
    except Exception:
        return False
    if isinstance(stype, bool) or not isinstance(stype, int):
        return False
    return (stype & _SOCK_TYPE_MASK) == socket.SOCK_STREAM


def _is_unix_socket_event(args):
    if _AF_UNIX is None or not args:
        return False
    try:
        return getattr(args[0], "family", None) == _AF_UNIX
    except Exception:
        return False


# A closed loopback port is a negative input, not an uncacheable reason.
# Probes must stay at or under this. A result other than ECONNREFUSED is
# conservative: the file is uncacheable.
_PROBE_TIMEOUT_S = 0.05
_CLOSED_PREFIX = "closed:"
_CONNECT_REASON = "socket.connect"
_EINPROGRESS = getattr(errno, "EINPROGRESS", 115)
_EALREADY = getattr(errno, "EALREADY", 114)
_EWOULDBLOCK = getattr(errno, "EWOULDBLOCK", errno.EAGAIN)
_EISCONN = getattr(errno, "EISCONN", 106)
# Set while a probe's own connect is in flight. The audit hook checks it
# before doing any work, so a probe never records itself or recurses.
_PROBING = threading.local()


def _canonical_connect_host(host, family, is_stream):
    """Return (canonical_host, is_loopback) for a probeable local connect, else (None, False).

    127.0.0.2 is a different listener from 127.0.0.1, so 127.0.0.0/8 is stored
    as written. ::1 stays ::1. localhost and an IPv4-mapped loopback are already
    resolved when the audit event fires. On Linux and macOS, stream connects to
    the unspecified address (0.0.0.0, ::, or ::ffff:0.0.0.0) reach the local
    machine and are probed the same way with is_loopback=False. A zone id, a
    non-local name, or a non-stream/unsupported-platform unspecified connect stays
    uncacheable.
    """
    h = _normalize_host_str(host)
    if not h or "%" in h:
        return (None, False)
    if h.lower() == "localhost":
        if family == socket.AF_INET6:
            return ("::1", True)
        return ("127.0.0.1", True)
    try:
        ip = ipaddress.ip_address(h)
    except ValueError:
        return (None, False)
    mapped = getattr(ip, "ipv4_mapped", None)
    if mapped is not None:
        if mapped.is_loopback:
            return (str(mapped), True)
        if mapped.is_unspecified:
            if _UNSPECIFIED_CONNECT_PLATFORM_OK and is_stream:
                return (str(mapped), False)
            return (None, False)
    if ip.is_loopback:
        if isinstance(ip, ipaddress.IPv6Address):
            return ("::1", True)
        return (str(ip), True)
    if ip.is_unspecified:
        if _UNSPECIFIED_CONNECT_PLATFORM_OK and is_stream:
            if isinstance(ip, ipaddress.IPv6Address):
                return ("::", False)
            return (str(ip), False)
        return (None, False)
    return (None, False)


def _connect_target(args):
    """Return (family, host, port, is_loopback) for a probeable local connect.

    None means "not a probeable local connect": the caller marks the file
    uncacheable. AF_UNIX and a non-numeric port take that path.
    """
    if not args:
        return None
    sock = args[0]
    try:
        family = sock.family
    except Exception:
        return None
    if family not in (socket.AF_INET, socket.AF_INET6):
        return None
    addr = args[1] if len(args) > 1 else None
    if not isinstance(addr, tuple) or len(addr) < 2:
        return None
    host, is_loopback = _canonical_connect_host(addr[0], family, _is_stream_socket(sock))
    if host is None:
        return None
    port = addr[1]
    if isinstance(port, bool) or not isinstance(port, int) or port < 0 or port > 65535:
        return None
    if ":" not in host:
        family = socket.AF_INET
    return (family, host, port, is_loopback)


def _closed_token(host, port):
    # [::1]:port matches net.JoinHostPort / net.SplitHostPort.
    if ":" in host:
        return "%s[%s]:%s" % (_CLOSED_PREFIX, host, port)
    return "%s%s:%s" % (_CLOSED_PREFIX, host, port)


def _addr_key(family, host, port):
    return (family, host, port)


def _to_text_arg(val):
    if isinstance(val, bytes):
        try:
            return os.fsdecode(val)
        except Exception:
            return repr(val)
    if isinstance(val, str):
        return val
    return str(val)


def _trunc_str(val, limit=_MAX_STR_LEN):
    if len(val) > limit:
        return val[:limit - 3] + "..."
    return val


def _format_host_port(host_str, port):
    if ":" in host_str:
        return "[%s]:%s" % (host_str, port)
    return "%s:%s" % (host_str, port)


def _parse_port_or_unix(addr_str):
    if not addr_str:
        return (None, None)
    if addr_str.startswith("["):
        idx = addr_str.rfind("]:")
        if idx > 0:
            try:
                return (int(addr_str[idx + 2:]), None)
            except ValueError:
                pass
    host, sep, port_str = addr_str.rpartition(":")
    if sep and ":" not in host:
        try:
            return (int(port_str), None)
        except ValueError:
            pass
    return (None, addr_str)


def _socket_event_info(args):
    sock = args[0] if args else None
    addr = args[1] if len(args) > 1 else None
    try:
        family = getattr(sock, "family", None)
    except Exception:
        family = None
    if (_AF_UNIX is not None and family == _AF_UNIX) or (family is None and isinstance(addr, (str, bytes))):
        if isinstance(addr, bytes):
            try:
                u = "@" + os.fsdecode(addr[1:]) if addr.startswith(b"\x00") else os.fsdecode(addr)
            except Exception:
                u = repr(addr)
        elif isinstance(addr, str):
            u = "@" + addr[1:] if addr.startswith("\x00") else addr
        else:
            u = repr(addr) if addr is not None else ""
        return (_trunc_str(u), False, None, None, u, "")
    if isinstance(addr, tuple) and len(addr) >= 2:
        raw_host = addr[0]
        host_str = _to_text_arg(raw_host).strip() if raw_host is not None else ""
        port_val = addr[1]
        port = port_val if (isinstance(port_val, int) and not isinstance(port_val, bool) and 0 <= port_val <= 65535) else None
        loopback = _is_loopback_host(host_str)
        local = loopback or _is_unspecified_host(host_str)
        addr_str = _format_host_port(host_str, port_val) if port is not None else repr(addr)
        return (_trunc_str(addr_str), loopback, local, port, None, host_str)
    addr_str = _trunc_str(repr(addr)) if addr is not None else ""
    return (addr_str, False, None, None, None, "")


def _subproc_info(args):
    exe = _to_path_str(args[0]) if args else None
    argv = args[1] if len(args) > 1 else None
    arg_list = []
    if isinstance(argv, (list, tuple)):
        if not exe and len(argv) > 0:
            exe = _to_path_str(argv[0])
        for a in argv[1:1 + _MAX_SUBPROC_ARGS]:
            arg_list.append(_trunc_str(_to_text_arg(a)))
    elif isinstance(argv, (str, bytes)):
        arg_list.append(_trunc_str(_to_text_arg(argv)))
    return (_trunc_str(exe or "", 300), arg_list)


def _evidence_dedup_key(ev):
    return (
        ev.get("reason", ""),
        ev.get("nodeid", ""),
        ev.get("address", ""),
        ev.get("loopback"),
        ev.get("local"),
        ev.get("executable", ""),
        tuple(ev.get("args") or ()),
        ev.get("detail", ""),
    )


def _add_evidence_locked(ctx, ev):
    ev_list = ctx.setdefault("evidence", [])
    if len(ev_list) >= _MAX_EVIDENCE:
        return None
    seen = ctx.setdefault("evidence_seen", set())
    dk = _evidence_dedup_key(ev)
    if dk in seen:
        return None
    seen.add(dk)
    ev_list.append(ev)
    return ev


def _add_evidence(ctx, ev):
    with _CTX_LOCK:
        return _add_evidence_locked(ctx, ev)


def _resolve_pending_binds_locked(ctx):
    pending = ctx.get("pending_binds")
    if not pending:
        return
    remaining = []
    for item in pending:
        sock_ref, host_str, ev_dict = item
        sock = sock_ref()
        if sock is None:
            continue
        try:
            gsn = sock.getsockname()
        except OSError:
            continue
        if isinstance(gsn, tuple) and len(gsn) >= 2 and isinstance(gsn[1], int) and gsn[1] > 0:
            actual_port = gsn[1]
            ctx.setdefault("bound_ports", set()).add(actual_port)
            if ev_dict is not None:
                ev_dict["address"] = _trunc_str(_format_host_port(host_str, actual_port))
                ctx["evidence_seen"] = {_evidence_dedup_key(e) for e in ctx.get("evidence", ())}
        else:
            remaining.append(item)
    ctx["pending_binds"] = remaining


def _resolve_pending_binds(ctx):
    if not ctx or not ctx.get("pending_binds"):
        return
    with _CTX_LOCK:
        _resolve_pending_binds_locked(ctx)


def _note_bind(ctx, args, nodeid):
    addr_str, loopback, local, port, unix_path, host_str = _socket_event_info(args)
    sock = args[0] if args else None
    with _CTX_LOCK:
        _resolve_pending_binds_locked(ctx)
        if unix_path is not None:
            ctx.setdefault("bound_unix", set()).add(unix_path)
            return
        if port is not None and port > 0:
            ctx.setdefault("bound_ports", set()).add(port)
        ev = {
            "reason": "socket.bind",
            "nodeid": nodeid,
            "address": addr_str,
            "loopback": loopback,
            "self_bound": True,
        }
        if local is not None:
            ev["local"] = local
        ev_dict = _add_evidence_locked(ctx, ev)
        if port == 0 and sock is not None:
            try:
                ctx.setdefault("pending_binds", []).append((weakref.ref(sock), host_str, ev_dict))
            except TypeError:
                pass


def _finalize_socket_evidence(ctx):
    with _CTX_LOCK:
        _resolve_pending_binds_locked(ctx)
        bound_ports = ctx.get("bound_ports") or set()
        bound_unix = ctx.get("bound_unix") or set()
        for ev in ctx.get("evidence") or ():
            reason = ev.get("reason")
            if reason not in ("socket.connect", "socket.bind", "socket.sendto", "socket.sendmsg"):
                continue
            if reason == "socket.bind":
                ev["self_bound"] = True
                continue
            addr_str = ev.get("address") or ""
            port, unix_path = _parse_port_or_unix(addr_str)
            if port is not None and port in bound_ports:
                ev["self_bound"] = True
            elif unix_path is not None and unix_path in bound_unix:
                ev["self_bound"] = True
            else:
                ev["self_bound"] = bool(ev.get("self_bound", False))


def _clean_evidence_list(items):
    out = []
    seen = set()
    for ev in items:
        if len(out) >= _MAX_EVIDENCE:
            break
        if not isinstance(ev, dict) or not ev.get("reason"):
            continue
        clean = {"reason": str(ev["reason"])}
        if ev.get("nodeid"):
            clean["nodeid"] = str(ev["nodeid"])
        if ev.get("address"):
            clean["address"] = str(ev["address"])
        if ev.get("loopback") is not None:
            clean["loopback"] = bool(ev["loopback"])
        if ev.get("local") is not None:
            clean["local"] = bool(ev["local"])
        if ev.get("self_bound") is not None:
            clean["self_bound"] = bool(ev["self_bound"])
        if ev.get("executable"):
            clean["executable"] = str(ev["executable"])
        if ev.get("args"):
            clean["args"] = [str(a) for a in ev["args"][:_MAX_SUBPROC_ARGS]]
        if ev.get("detail"):
            clean["detail"] = str(ev["detail"])
        dk = _evidence_dedup_key(clean)
        if dk in seen:
            continue
        seen.add(dk)
        out.append(clean)
    return out


def _note_loopback_connect(ctx, target, nodeid):
    """Remember a local address (loopback or unspecified). The probe happens after the file's tests."""
    key = _addr_key(target[0], target[1], target[2])
    is_loopback = bool(target[3]) if len(target) > 3 else True
    with _CTX_LOCK:
        ctx.setdefault("loopback", set()).add(key)
        ev_list = ctx.setdefault("loopback_events", [])
        seen = ctx.setdefault("loopback_ev_seen", set())
        dk = (key, nodeid)
        if len(ev_list) < _MAX_EVIDENCE and dk not in seen:
            seen.add(dk)
            ev_list.append((key, nodeid, _format_host_port(target[1], target[2]), is_loopback))


def _probe_is_refused(family, host, port):
    """Non-blocking connect on a raw socket. True only for ECONNREFUSED.

    Called only after the file's tests have finished, so it cannot steal an
    accept from a server the test itself started. The socket comes from
    _socket, and _PROBING is set before connect, so the probe's own audit
    event is ignored and does not start another probe.
    """
    if getattr(_PROBING, "depth", 0):
        return False
    _PROBING.depth = 1
    try:
        return _probe_is_refused_raw(family, host, port)
    finally:
        _PROBING.depth = 0


def _probe_socket(family):
    """A stream socket whose connect does not re-enter the audit hook.

    _socket.socket is the C socket. Wrapping that fd in socket.socket would
    fire socket.connect again, so the probe stays on the raw object and
    select() watches its fileno.
    """
    raw = _raw_socket.socket(family, _raw_socket.SOCK_STREAM)
    if isinstance(raw, int):
        owned = socket.socket(family, socket.SOCK_STREAM, fileno=raw)
        return owned, owned.fileno(), owned
    return raw, raw.fileno(), raw


def _probe_is_refused_raw(family, host, port):
    try:
        connector, fd, owned = _probe_socket(family)
    except (OSError, TypeError, ValueError, AttributeError):
        return False
    try:
        try:
            connector.setblocking(False)
        except (OSError, AttributeError):
            return False
        err = None
        try:
            connector.connect((host, port))
        except OSError as exc:
            err = exc.errno
        if err is None or err in (_EINPROGRESS, _EALREADY, _EWOULDBLOCK, errno.EAGAIN):
            try:
                _, writable, _ = select.select([], [fd], [], _PROBE_TIMEOUT_S)
            except (OSError, TypeError, ValueError):
                return False
            if not writable:
                return False
            try:
                err = owned.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR)
            except OSError:
                return False
        if err in (0, _EISCONN):
            return False
        return err == errno.ECONNREFUSED
    finally:
        try:
            owned.close()
        except OSError:
            pass


def _probe_recorded(ctx):
    """One probe per recorded address, after the file's tests have finished.

    Refused becomes closed:<host>:<port>. Anything else is uncacheable with
    the same reason a connect has always produced.
    """
    if ctx.get("probed"):
        return
    ctx["probed"] = True
    seen = ctx.get("loopback")
    if not seen:
        return
    closed = ctx.setdefault("closed_ports", set())
    unclosed = set()
    for key in list(seen):
        family, host, port = key
        if _probe_is_refused(family, host, port):
            closed.add(_closed_token(host, port))
        else:
            ctx["uncacheable"].add(_CONNECT_REASON)
            unclosed.add(key)
    if unclosed:
        with _CTX_LOCK:
            for ev_key, nodeid, addr_str, is_loopback in list(ctx.get("loopback_events", ())):
                if ev_key in unclosed:
                    _add_evidence_locked(ctx, {
                        "reason": _CONNECT_REASON,
                        "nodeid": nodeid,
                        "address": addr_str,
                        "loopback": is_loopback,
                        "local": True,
                        "self_bound": False,
                    })


_ORIG_GETADDRINFO = socket.getaddrinfo
# host -> True when this process saw the wrapper fail with EAI_NONAME (or
# EAI_NODATA). An audit event for a host that is not here was a C caller
# bypassing the wrapper, and that file stays uncacheable.
_RESOLVE_OBSERVED = {}
_RESOLVE_LOCK = threading.Lock()
# Threads currently inside the wrapped getaddrinfo. The audit event fires
# inside the original call, before the wrapper knows the outcome, so the
# hook defers the decision until the wrapper returns. A thread that is not
# in this set is a C caller: that event stays uncacheable.
_RESOLVE_IN_WRAPPER = threading.local()
# Names this process saw fail with EAI_NONAME before a file context existed
# (a fixture that resolves during setup, before pytest_runtest_protocol).
# Flushed onto the current file once one is set.
_PENDING_UNRESOLVED = set()


def _is_noname(exc):
    if not isinstance(exc, OSError):
        return False
    if _EAI_NONAME is not None and exc.errno == _EAI_NONAME:
        return True
    if _EAI_NODATA is not None and exc.errno == _EAI_NODATA:
        return True
    return False


def _host_of_getaddrinfo(args):
    if not args:
        return None
    host = args[0]
    if isinstance(host, bytes):
        try:
            host = host.decode("ascii")
        except UnicodeDecodeError:
            return None
    if not isinstance(host, str) or not host.strip():
        return None
    return host.strip()


def _note_unresolved(host):
    """Record unresolved:<host> on the file the main thread is running.

    Process-wide, like the audit attribution: asyncio runs getaddrinfo on an
    executor thread, and a test may call it from a threading.Thread. Both
    still belong to the file the main thread is running. A resolution that
    happens before any file is current is kept and flushed onto the file
    once pytest sets one.
    """
    token = _UNRESOLVED_PREFIX + host
    key = _current_file() or _CHILD_FILE[0]
    if not key:
        with _RESOLVE_LOCK:
            _PENDING_UNRESOLVED.add(token)
        return
    _flush_pending_unresolved(key)
    _get_ctx(key).setdefault("unresolved", set()).add(token)


def _flush_pending_unresolved(key):
    if not key:
        return
    with _RESOLVE_LOCK:
        pending = list(_PENDING_UNRESOLVED)
        _PENDING_UNRESOLVED.clear()
    if not pending:
        return
    ctx = _get_ctx(key)
    ctx.setdefault("unresolved", set()).update(pending)


def _in_wrapped_getaddrinfo():
    return bool(getattr(_RESOLVE_IN_WRAPPER, "depth", 0))


def _wrapped_getaddrinfo(host, port, family=0, type=0, proto=0, flags=0):
    """Observe the outcome of one resolution, then return what the original did.

    A non-loopback host that fails with EAI_NONAME (or EAI_NODATA) is a
    negative input. A success, or any other failure, leaves the file
    uncacheable: the result depended on a resolver this process cannot replay.
    The audit event fires inside the original call, before this function
    knows the outcome, so the hook defers while depth is non-zero.
    """
    depth = getattr(_RESOLVE_IN_WRAPPER, "depth", 0)
    _RESOLVE_IN_WRAPPER.depth = depth + 1
    try:
        try:
            result = _ORIG_GETADDRINFO(host, port, family, type, proto, flags)
        except OSError as exc:
            name = _host_of_getaddrinfo((host,))
            if name and not _is_loopback_host(name):
                noname = _is_noname(exc)
                with _RESOLVE_LOCK:
                    _RESOLVE_OBSERVED[name] = noname
                if noname:
                    _note_unresolved(name)
                else:
                    ctx = _get_ctx()
                    ctx["uncacheable"].add(_GETADDRINFO_REASON)
                    port_str = _to_text_arg(port) if port not in (None, 0, "") else ""
                    cause = "%s:%s" % (name, port_str) if port_str else name
                    _add_evidence(ctx, {
                        "reason": _GETADDRINFO_REASON,
                        "nodeid": _current_nodeid(),
                        "detail": _trunc_str("%s (%s)" % (cause, type(exc).__name__)),
                    })
            raise
        name = _host_of_getaddrinfo((host,))
        if name and not _is_loopback_host(name):
            with _RESOLVE_LOCK:
                _RESOLVE_OBSERVED[name] = False
            ctx = _get_ctx()
            ctx["uncacheable"].add(_GETADDRINFO_REASON)
            port_str = _to_text_arg(port) if port not in (None, 0, "") else ""
            cause = "%s:%s" % (name, port_str) if port_str else name
            _add_evidence(ctx, {
                "reason": _GETADDRINFO_REASON,
                "nodeid": _current_nodeid(),
                "detail": _trunc_str(cause),
            })
        return result
    finally:
        _RESOLVE_IN_WRAPPER.depth = depth


def _resolve_was_observed(host):
    if not isinstance(host, str):
        return False
    with _RESOLVE_LOCK:
        return host in _RESOLVE_OBSERVED and _RESOLVE_OBSERVED[host]


def _stdlib_posix_spawn_code():
    """Code object of subprocess.Popen._posix_spawn, or None if it has none."""
    try:
        import subprocess
        meth = subprocess.Popen._posix_spawn
    except (ImportError, AttributeError):
        return None
    return getattr(meth, "__code__", None)


_STDLIB_POSIX_SPAWN_CODE = _stdlib_posix_spawn_code()


def _posix_spawn_from_subprocess_popen():
    """True when this os.posix_spawn was raised by the stdlib Popen method.

    Identity with subprocess.Popen._posix_spawn.__code__. That method runs
    only after the subprocess.Popen audit event for the same child, so the
    spawn was already counted. A same-named function elsewhere does not match.
    No attribute, or a frame that cannot be read: the caller counts the event.
    """
    want = _STDLIB_POSIX_SPAWN_CODE
    if want is None:
        return False
    try:
        frame = sys._getframe(1)
    except ValueError:
        return False
    while frame is not None:
        if frame.f_code is want:
            return True
        frame = frame.f_back
    return False


def _audit_hook(event, args):
    # A probe sets this before its own connect. Returning here is what stops
    # the probe from recording itself and from recursing into another probe.
    if getattr(_PROBING, "depth", 0):
        return
    if event == "os.fork" and _INTERNAL_FORK[0]:
        return
    if event.startswith(("socket.", "subprocess.", "os.")):
        _resolve_pending_binds(_CTX.get(_ctx_key()))
    if event == "socket.connect":
        nid = _current_nodeid()
        target = _connect_target(args)
        if target is None:
            ctx = _get_ctx()
            ctx["uncacheable"].add(event)
            addr_str, loopback, local, _, _, _ = _socket_event_info(args)
            ev = {
                "reason": event,
                "nodeid": nid,
                "address": addr_str,
                "loopback": loopback,
                "self_bound": False,
            }
            if local is not None:
                ev["local"] = local
            _add_evidence(ctx, ev)
            return
        # Record only. A connect from inside the hook would be visible to the
        # test (it can accept the probe instead of the test's own connection).
        # The audit event still carries the address for blocking, non-blocking
        # and asyncio connects. _CURRENT_FILE is process-wide, so a connect on
        # another thread is attributed to the file the main thread is running.
        _note_loopback_connect(_get_ctx(), target, nid)
        return
    if event in ("subprocess.Popen", "os.posix_spawn"):
        # Popen raises subprocess.Popen and, on the posix_spawn path, also
        # os.posix_spawn from subprocess._posix_spawn. One child, one count.
        # Origin unknown: count, so a child with no done record stays untraced.
        if event == "os.posix_spawn" and _posix_spawn_from_subprocess_popen():
            return
        exe = args[0] if args else None
        env_arg = None
        if event == "subprocess.Popen" and len(args) > 3:
            env_arg = args[3]
        elif event == "os.posix_spawn" and len(args) > 2:
            env_arg = args[2]
        nid = _current_nodeid()
        exe_str, arg_list = _subproc_info(args)
        cur = _current_file() or _CHILD_FILE[0]
        if cur and _SUBPROC_DIR and _is_session_python(exe, env_arg):
            ctx = _get_ctx(cur)
            with _CTX_LOCK:
                ctx["python_spawns"] = ctx.get("python_spawns", 0) + 1
                ev_list = ctx.setdefault("python_spawn_ev", [])
                if len(ev_list) < _MAX_EVIDENCE:
                    ev_list.append({
                        "executable": exe_str,
                        "args": arg_list,
                        "nodeid": nid,
                    })
        else:
            ctx = _get_ctx()
            ctx["uncacheable"].add(event)
            _add_evidence(ctx, {
                "reason": event,
                "nodeid": nid,
                "executable": exe_str,
                "args": arg_list,
            })
        return
    if event in ("os.system", "os.fork") or event.startswith("os.exec"):
        nid = _current_nodeid()
        ctx = _get_ctx()
        ctx["uncacheable"].add(event)
        if event.startswith("os.exec"):
            exe_str, arg_list = _subproc_info(args)
            _add_evidence(ctx, {
                "reason": event,
                "nodeid": nid,
                "executable": exe_str,
                "args": arg_list,
            })
        elif event == "os.system":
            cmd_str = _to_text_arg(args[0]) if args else ""
            _add_evidence(ctx, {
                "reason": event,
                "nodeid": nid,
                "detail": _trunc_str(cmd_str),
            })
        else:
            _add_evidence(ctx, {
                "reason": event,
                "nodeid": nid,
            })
        return
    if event in _NAME_RESOLUTION_EVENTS:
        host = args[0] if args else None
        if isinstance(host, bytes):
            try:
                host = host.decode("ascii")
            except UnicodeDecodeError:
                host = None
        if not _is_loopback_host(host):
            # The event fires inside the call, before the wrapper knows the
            # outcome. A thread that is inside the wrapper defers: the wrapper
            # records unresolved:<host> on EAI_NONAME, or marks the file
            # uncacheable for any other outcome, after the call returns.
            # Attribution is process-wide: an executor thread or a
            # threading.Thread still belongs to the file the main thread runs.
            # An event this wrapper did not observe (C code calling the
            # resolver) stays uncacheable.
            if event == "socket.getaddrinfo" and _in_wrapped_getaddrinfo():
                return
            if event == "socket.getaddrinfo" and _resolve_was_observed(host):
                return
            ctx = _get_ctx()
            ctx["uncacheable"].add(event)
            detail = _to_text_arg(host) if host is not None else ""
            if event == "socket.getaddrinfo" and len(args) > 1 and args[1] not in (None, 0, ""):
                detail = "%s:%s" % (detail, _to_text_arg(args[1])) if detail else _to_text_arg(args[1])
            _add_evidence(ctx, {
                "reason": event,
                "nodeid": _current_nodeid(),
                "detail": _trunc_str(detail),
            })
        return
    if event in _SOCKET_ADDR_EVENTS:
        nid = _current_nodeid()
        if event == "socket.bind":
            ctx = _get_ctx()
            if not _is_unix_socket_event(args):
                ctx["uncacheable"].add(event)
            _note_bind(ctx, args, nid)
            return
        if not _is_unix_socket_event(args):
            ctx = _get_ctx()
            ctx["uncacheable"].add(event)
            addr_str, loopback, local, _, _, _ = _socket_event_info(args)
            ev = {
                "reason": event,
                "nodeid": nid,
                "address": addr_str,
                "loopback": loopback,
                "self_bound": False,
            }
            if local is not None:
                ev["local"] = local
            _add_evidence(ctx, ev)
        return
    if event not in ("open", "os.listdir", "os.scandir"):
        return
    if not _enter_hook():
        return
    try:
        if not args:
            return
        if event in ("os.listdir", "os.scandir") and _is_stdlib_loader_caller():
            return
        raw_path = args[0]
        if event in ("os.listdir", "os.scandir") and raw_path is None:
            raw_path = "."
        path_str = _to_path_str(raw_path)
        if not path_str:
            return
        abs_path, in_repo = _classify_path(path_str)
        if not in_repo:
            return
        ctx = _get_ctx()
        if event == "open":
            mode = args[1] if len(args) > 1 else None
            flags = args[2] if len(args) > 2 else None
            if abs_path not in ctx["reads"] and abs_path not in ctx["outputs"]:
                if _is_write_open(mode, flags):
                    ctx["outputs"].add(abs_path)
                else:
                    ctx["reads"].add(abs_path)
        else:
            if abs_path not in ctx["outputs"]:
                ctx["reads"].add(abs_path)
    finally:
        _leave_hook()


def _decode_env_key(key):
    if isinstance(key, bytes):
        return os.fsdecode(key)
    return key if isinstance(key, str) else None


def _should_record_env_key(key):
    if not isinstance(key, (str, bytes)):
        return None
    k = os.fsdecode(key) if isinstance(key, bytes) else key
    if not k or k in _IGNORED_ENV_KEYS or k.startswith("PTC_") or k.startswith("PYTESTCACHE_"):
        return None
    return k


def _is_active_env_iter_key(key, decoded=None):
    dk = decoded if decoded is not None else _decode_env_key(key)
    if dk is None:
        return False
    stack = getattr(_IN_HOOK, "iter_stack", None)
    if stack:
        for slot in reversed(stack):
            if slot[0] is not None and _decode_env_key(slot[0]) == dk:
                slot[0] = None
                return True
    pending = getattr(_IN_HOOK, "pending_listing", None)
    if pending is not None:
        keys, idx = pending
        if idx < len(keys) and _decode_env_key(keys[idx]) == dk:
            idx += 1
            if idx >= len(keys):
                _IN_HOOK.pending_listing = None
            else:
                _IN_HOOK.pending_listing = (keys, idx)
            return True
        _IN_HOOK.pending_listing = None
    return False


def _env_enum_iter(self):
    stack = getattr(_IN_HOOK, "iter_stack", None)
    if stack is None:
        stack = []
        _IN_HOOK.iter_stack = stack
    slot = [None]
    unconsumed = []
    completed = False
    stack.append(slot)
    try:
        for k in _ORIG_ENVIRON_ITER(self):
            slot[0] = k
            yield k
            if slot[0] is not None:
                unconsumed.append(slot[0])
                slot[0] = None
        completed = True
    finally:
        if stack and stack[-1] is slot:
            stack.pop()
        elif slot in stack:
            stack.remove(slot)
        if completed and unconsumed:
            _IN_HOOK.pending_listing = (unconsumed, 0)


def _wrapped_iter(self):
    if getattr(_IN_HOOK, "active", False) or _is_pytest_internal_caller():
        return _ORIG_ENVIRON_ITER(self)
    _get_ctx()["env_reads"].add(_ENV_NAMES_KEY)
    _IN_HOOK.pending_listing = None
    return _env_enum_iter(self)


def _env_key_already_recorded(k):
    """True when this context already stored k. No stack walk on a repeated read."""
    key = _current_file() or _CHILD_FILE[0] or "<session>"
    with _CTX_LOCK:
        entry = _CTX.get(key)
        return entry is not None and k in entry["env_reads"]


def _env_enum_pending():
    """True when an environ iteration is in flight or has unconsumed keys.

    A repeated read must still run the slow path then: getitem consumes the
    pending key, contains cancels the listing. With neither set, a repeated
    or ignored key has nothing to record and nothing to cancel.
    """
    stack = getattr(_IN_HOOK, "iter_stack", None)
    if stack:
        return True
    return getattr(_IN_HOOK, "pending_listing", None) is not None


def _wrapped_getitem(self, key):
    if getattr(_IN_HOOK, "active", False):
        return _ORIG_ENVIRON_GETITEM(self, key)
    k = _should_record_env_key(key)
    # Ignored keys must still advance any active/pending env enumeration so they
    # do not desynchronize dict(os.environ) / os.environ.copy().
    if k is None:
        if _env_enum_pending() and not _is_pytest_internal_caller():
            _is_active_env_iter_key(key)
        return _ORIG_ENVIRON_GETITEM(self, key)
    if _env_key_already_recorded(k) and not _env_enum_pending():
        return _ORIG_ENVIRON_GETITEM(self, key)
    if not _is_pytest_internal_caller():
        # Consume a pending enumeration even when k is already recorded:
        # the old wrapper did that before deciding to add.
        if not _is_active_env_iter_key(key, k) and not _env_key_already_recorded(k):
            _get_ctx()["env_reads"].add(k)
    return _ORIG_ENVIRON_GETITEM(self, key)


def _wrapped_contains(self, key):
    if getattr(_IN_HOOK, "active", False):
        return _ORIG_ENVIRON_CONTAINS(self, key)
    k = _should_record_env_key(key)
    # A repeated recorded key with no pending listing has nothing to cancel.
    # An ignored key never cancelled one either.
    if k is None or (_env_key_already_recorded(k) and not _env_enum_pending()):
        return _ORIG_ENVIRON_CONTAINS(self, key)
    if not _is_pytest_internal_caller():
        _IN_HOOK.pending_listing = None
        if not _env_key_already_recorded(k):
            _get_ctx()["env_reads"].add(k)
    return _ORIG_ENVIRON_CONTAINS(self, key)


def _setup_monitoring():
    global _STATIC_ONLY, _MON, _MON_TOOL
    mon = getattr(sys, "monitoring", None)
    if mon is None:
        _STATIC_ONLY = True
        return
    for tid in (3, 4, 2, 5, 1):
        try:
            mon.use_tool_id(tid, "ptc")
            _MON = mon
            _MON_TOOL = tid
            break
        except ValueError:
            continue
    if _MON is None:
        _STATIC_ONLY = True
        return

    def _py_start_cb(code, offset):
        info = _CODE_CACHE.get(code, -1)
        if info == -1:
            info = _classify_started_code(code)
            _CODE_CACHE[code] = info
        if info is not None:
            # The main thread owns _CURRENT_FILE. A PY_START on that thread
            # reads the context without the lock. Another thread still takes
            # it: its event belongs to the file the main thread is running.
            if threading.current_thread() is threading.main_thread():
                _note_executed_main(info)
            else:
                _get_ctx()["executed_funcs"].add(info)
        return _MON.DISABLE

    _MON.register_callback(_MON_TOOL, _MON.events.PY_START, _py_start_cb)
    _MON.set_events(_MON_TOOL, _MON.events.PY_START)


def _classify_started_code(code):
    """Return (relpath, firstlineno, qualname) for a repo function, else None.

    Called once per code object. The realpath of the file is memoized by
    directory and filename: a module's functions share both.
    """
    name = code.co_name
    flags = code.co_flags
    # Real functions only. <module> and class bodies run at import and are
    # covered by the skeleton. Lambdas and comprehensions are covered by the
    # enclosing function body or the skeleton. CO_OPTIMIZED|CO_NEWLOCALS is
    # the function-code flag pair (inspect.CO_OPTIMIZED, inspect.CO_NEWLOCALS).
    if not ((flags & 0x1) and (flags & 0x2)) or name in (
        "<module>", "<lambda>", "<genexpr>", "<listcomp>", "<setcomp>", "<dictcomp>",
    ):
        return None
    fn = code.co_filename
    if not fn or fn.startswith("<"):
        return None
    abs_fn, in_repo = _realpath_cached(fn)
    if not in_repo:
        return None
    qual = getattr(code, "co_qualname", name)
    return (_rel_repo(abs_fn), int(code.co_firstlineno), str(qual))


def _realpath_cached(fn):
    """realpath plus the repo check, memoized on (directory, filename)."""
    directory, filename = os.path.split(fn)
    key = (directory, filename)
    hit = _FN_DIR_CACHE.get(key)
    if hit is not None:
        return hit
    abs_fn = os.path.realpath(fn)
    hit = (abs_fn, _is_repo_path(abs_fn))
    _FN_DIR_CACHE[key] = hit
    return hit


def _note_executed_main(info):
    """Record one executed function from the main thread.

    The context for the current file already exists once collection or a
    previous event created it, which is the common case: the add is then a
    set insertion with no lock. Creating the context still takes the lock so
    a worker thread's PY_START cannot insert a second dict for the same key.
    """
    key = _current_file() or _CHILD_FILE[0] or "<session>"
    entry = _CTX.get(key)
    if entry is None:
        with _CTX_LOCK:
            entry = _CTX.get(key)
            if entry is None:
                entry = _new_ctx_entry()
                _CTX[key] = entry
    entry["executed_funcs"].add(info)


def _executed_funcs_of(ctx):
    return [
        {"file": fn, "firstLineno": ln, "qualname": qn}
        for (fn, ln, qn) in sorted(ctx.get("executed_funcs", set()))
    ]


def _zero_probes():
    n = len(_PROBE_HITS)
    if n:
        _PROBE_HITS[:] = b"\x00" * n


def _flush_probes(ctx_key=None):
    if not _PROBE_MODE or not _PROBE_HITS:
        return
    hit_indices = []
    with _PROBE_LOCK:
        hits = _PROBE_HITS
        pos = 0
        while True:
            idx = hits.find(b"\x01", pos)
            if idx < 0:
                break
            hit_indices.append(idx)
            pos = idx + 1
        if hit_indices:
            hits[:] = b"\x00" * len(hits)
    if not hit_indices:
        return
    entry = _get_ctx(ctx_key)
    funcs = entry["executed_funcs"]
    for idx in hit_indices:
        if idx < len(_PROBE_TABLE):
            funcs.add(_PROBE_TABLE[idx])


def _load_known_test_files():
    if not _FILES_FILE or not os.path.isfile(_FILES_FILE):
        return
    try:
        with open(_FILES_FILE, "r", encoding="utf-8") as fh:
            for line in fh:
                p = line.strip()
                if p:
                    _KNOWN_TEST_FILES.add(os.path.realpath(p))
    except OSError:
        pass


def _is_test_or_conftest_path(abs_path):
    base = os.path.basename(abs_path)
    if base == "conftest.py":
        return True
    if (base.startswith("test_") and base.endswith(".py")) or base.endswith("_test.py"):
        return True
    if abs_path in _KNOWN_TEST_FILES:
        return True
    return False


def _should_probe_path(abs_path):
    if not abs_path.endswith(".py"):
        return False
    if _is_test_or_conftest_path(abs_path):
        return False
    if not _is_repo_path(abs_path):
        return False
    return os.path.isfile(abs_path)


def _instrument_source(source_bytes, filename, relpath):
    source = importlib.util.decode_source(source_bytes)
    tree = ast.parse(source, filename=filename)
    entries = []
    slice_nodes = []
    _FunctionDef = ast.FunctionDef
    _AsyncFunctionDef = ast.AsyncFunctionDef
    _ClassDef = ast.ClassDef
    _Expr = ast.Expr
    _Constant = ast.Constant
    _Assign = ast.Assign
    _Subscript = ast.Subscript
    _Name = ast.Name
    _Load = ast.Load
    _Store = ast.Store

    def _visit_stmts(stmts, prefix, in_func):
        for node in stmts:
            if isinstance(node, (_FunctionDef, _AsyncFunctionDef)):
                if prefix:
                    qn = "%s.<locals>.%s" % (prefix, node.name) if in_func else "%s.%s" % (prefix, node.name)
                else:
                    qn = node.name
                def_line = int(node.decorator_list[0].lineno) if node.decorator_list else int(node.lineno)
                body = node.body
                if body:
                    first = body[0]
                    ins = 1 if (isinstance(first, _Expr) and isinstance(first.value, _Constant) and isinstance(first.value.value, str)) else 0
                    ref = body[ins] if ins < len(body) else first
                    ln = ref.lineno
                    col = ref.col_offset
                    eln = getattr(ref, "end_lineno", ln)
                    ecol = getattr(ref, "end_col_offset", col)
                    sl = _Constant(value=0, lineno=ln, col_offset=col, end_lineno=eln, end_col_offset=ecol)
                    probe_stmt = _Assign(
                        targets=[
                            _Subscript(
                                value=_Name(id="__ptc_hits__", ctx=_Load(), lineno=ln, col_offset=col, end_lineno=eln, end_col_offset=ecol),
                                slice=sl,
                                ctx=_Store(),
                                lineno=ln, col_offset=col, end_lineno=eln, end_col_offset=ecol,
                            )
                        ],
                        value=_Constant(value=1, lineno=ln, col_offset=col, end_lineno=eln, end_col_offset=ecol),
                        lineno=ln, col_offset=col, end_lineno=eln, end_col_offset=ecol,
                    )
                    entries.append((relpath, def_line, qn))
                    slice_nodes.append(sl)
                    body.insert(ins, probe_stmt)
                    _visit_stmts(body[ins + 1:], qn, True)
            elif isinstance(node, _ClassDef):
                if prefix:
                    qn = "%s.<locals>.%s" % (prefix, node.name) if in_func else "%s.%s" % (prefix, node.name)
                else:
                    qn = node.name
                _visit_stmts(node.body, qn, False)
            else:
                for attr in ("body", "orelse", "finalbody"):
                    sub = getattr(node, attr, None)
                    if sub:
                        _visit_stmts(sub, prefix, in_func)
                for attr in ("handlers", "cases"):
                    sub = getattr(node, attr, None)
                    if sub:
                        for item in sub:
                            ibody = getattr(item, "body", None)
                            if ibody:
                                _visit_stmts(ibody, prefix, in_func)

    _visit_stmts(tree.body, "", False)
    return tree, entries, slice_nodes


class _ProbeLoader:
    def __init__(self, orig, abs_path):
        self._orig = orig
        self._abs_path = abs_path

    def create_module(self, spec):
        return self._orig.create_module(spec)

    def exec_module(self, module):
        path = self._orig.get_filename(module.__name__)
        try:
            data = self._orig.get_data(path)
            relpath = _rel_repo(self._abs_path)
            tree, entries, slice_nodes = _instrument_source(data, path, relpath)
            with _PROBE_LOCK:
                base = len(_PROBE_TABLE)
                for i, sl in enumerate(slice_nodes):
                    sl.value = base + i
                code = compile(tree, path, "exec", dont_inherit=True, optimize=-1)
                _PROBE_TABLE.extend(entries)
                if entries:
                    _PROBE_HITS.extend(b"\x00" * len(entries))
                _INSTRUMENTED_FILES.add(relpath)
        except Exception:
            return self._orig.exec_module(module)
        module.__dict__["__ptc_hits__"] = _PROBE_HITS
        exec(code, module.__dict__)

    def get_filename(self, fullname):
        return self._orig.get_filename(fullname)

    def get_data(self, path):
        return self._orig.get_data(path)

    def is_package(self, fullname):
        return self._orig.is_package(fullname)

    def get_code(self, fullname):
        return self._orig.get_code(fullname)

    def get_source(self, fullname):
        return self._orig.get_source(fullname)

    def __getattr__(self, name):
        return getattr(self._orig, name)


class _ProbeFinder:
    def find_spec(self, fullname, path=None, target=None):
        try:
            idx = sys.meta_path.index(self)
        except ValueError:
            return None
        downstream = sys.meta_path[idx + 1:]
        # If pytest's assertion rewriter sits downstream, let it inspect first.
        for finder in downstream:
            if type(finder).__name__ == "AssertionRewritingHook":
                find_spec = getattr(finder, "find_spec", None)
                if find_spec is not None:
                    rw_spec = find_spec(fullname, path, target)
                    if rw_spec is not None:
                        return rw_spec
        spec = None
        for finder in downstream:
            find_spec = getattr(finder, "find_spec", None)
            if find_spec is None:
                continue
            spec = find_spec(fullname, path, target)
            if spec is not None:
                break
        if spec is None or type(spec.loader) is not importlib.machinery.SourceFileLoader:
            return spec
        origin = spec.origin
        if not origin or not isinstance(origin, str):
            return spec
        abs_path = os.path.realpath(origin)
        if not _should_probe_path(abs_path):
            return spec
        spec.loader = _ProbeLoader(spec.loader, abs_path)
        return spec


def _ensure_probe_finder_position():
    if _PROBE_FINDER is None:
        return
    if _PROBE_FINDER in sys.meta_path:
        cur_idx = sys.meta_path.index(_PROBE_FINDER)
    else:
        cur_idx = -1
    rw_idx = -1
    for i, mf in enumerate(sys.meta_path):
        if type(mf).__name__ == "AssertionRewritingHook":
            rw_idx = i
            break
    want_idx = rw_idx + 1 if rw_idx >= 0 else 0
    if cur_idx == want_idx:
        return
    if cur_idx >= 0:
        sys.meta_path.pop(cur_idx)
        if cur_idx < want_idx:
            want_idx -= 1
    sys.meta_path.insert(want_idx, _PROBE_FINDER)


def _setup_probes():
    global _PROBE_FINDER
    if not _PROBE_MODE or _raw_env("PTC_DISCOVER_MODE", "") == "walk":
        return
    _load_known_test_files()
    if _PROBE_FINDER is None:
        _PROBE_FINDER = _ProbeFinder()
    _ensure_probe_finder_position()


def _restart_monitoring():
    # A forked child inherits DISABLED events from the parent. restart_events
    # re-arms PY_START so a function the zygote already ran is recorded again
    # when the child's tests call it.
    if _MON is not None:
        _MON.restart_events()


def _after_fork_child():
    global _CTX_LOCK, _PROBE_LOCK
    _CTX_LOCK = threading.Lock()
    _PROBE_LOCK = threading.Lock()
    _RESOLVE_OBSERVED.clear()
    _PENDING_UNRESOLVED.clear()
    _CTX.clear()
    _FILE_TESTS.clear()
    _FILE_TEST_REASONS.clear()
    _FILE_TEST_LOCATIONS.clear()
    _FILE_ERRORS.clear()
    _FILE_DURATIONS.clear()
    _FILE_T0.clear()
    _EXPECTED_BY_FILE.clear()
    _COLLECT_ERRORS.clear()
    _COLLECT_SKIPPED.clear()
    _COLLECT_STACK.clear()
    _CHILD_REPORTS.clear()
    _LAST_RUN_FILE[0] = None
    _CURRENT_NODEID[0] = None
    _IN_HOOK.iter_stack = None
    _IN_HOOK.pending_listing = None
    if _PROBE_MODE:
        _zero_probes()
    _restart_monitoring()


socket.getaddrinfo = _wrapped_getaddrinfo
sys.addaudithook(_audit_hook)
os._Environ.__getitem__ = _wrapped_getitem
os._Environ.__contains__ = _wrapped_contains
os._Environ.__iter__ = _wrapped_iter
_HOOKS_INSTALLED = True
_setup_subproc_env()
if _PROBE_MODE:
    _setup_probes()
else:
    _setup_monitoring()
if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_after_fork_child)


def _slug(path):
    return hashlib.sha1(path.encode("utf-8")).hexdigest()[:20]


def _repo_modules_from_sys():
    mods = set()
    for mod in list(sys.modules.values()):
        fn = getattr(mod, "__file__", None)
        if not fn:
            continue
        abs_fn = os.path.realpath(fn)
        if _is_repo_path(abs_fn):
            mods.add(_rel_repo(abs_fn))
    return sorted(mods)


def _fd_dir():
    if os.path.isdir("/dev/fd"):
        return "/dev/fd"
    if os.path.isdir("/proc/self/fd"):
        return "/proc/self/fd"
    return None


def _socket_family_name(family):
    for name in ("AF_UNIX", "AF_INET", "AF_INET6"):
        if getattr(socket, name, None) == family:
            return name
    return "AF_%s" % family


def _peer_text(dup_sock):
    try:
        peer = dup_sock.getpeername()
    except OSError as exc:
        return "peer-error %s" % exc.errno
    except (ValueError, TypeError):
        return "peer-error"
    if isinstance(peer, bytes):
        return "peer " + os.fsdecode(peer)
    if isinstance(peer, str):
        return "peer " + peer
    try:
        return "peer " + repr(peer)
    except Exception:
        return "peer ?"


def _socket_stat(fd):
    """(st_dev, st_ino) of a socket fd, or None. A dup shares this pair."""
    try:
        st = os.fstat(fd)
    except OSError:
        return None
    if not stat.S_ISSOCK(st.st_mode):
        return None
    return (st.st_dev, st.st_ino)


def _open_socket_fd(fd):
    """A socket object for fd whose .family is the kernel's, not a label we passed.

    socket.fromfd(fd, AF_INET, ...) reports AF_INET whatever the socket is.
    socket.socket(fileno=dup) reads the real family. The dup is ours to close.
    """
    try:
        dup_fd = os.dup(fd)
    except OSError:
        return None
    try:
        return socket.socket(fileno=dup_fd)
    except (OSError, ValueError):
        try:
            os.close(dup_fd)
        except OSError:
            pass
        return None


def _describe_connected_socket(fd):
    """fd/family/peer of a connected socket, or None when it is not one."""
    if _socket_stat(fd) is None:
        return None
    dup_sock = _open_socket_fd(fd)
    if dup_sock is None:
        return None
    try:
        try:
            dup_sock.getpeername()
        except (OSError, ValueError):
            return None
        try:
            family = _socket_family_name(dup_sock.family)
        except (OSError, AttributeError):
            family = "AF_?"
        return "fd %d %s %s" % (fd, family, _peer_text(dup_sock))
    finally:
        try:
            dup_sock.close()
        except OSError:
            pass


def _iter_fd_numbers(fd_dir):
    try:
        names = os.listdir(fd_dir)
    except OSError:
        return
    for name in names:
        try:
            yield int(name)
        except ValueError:
            continue


def _socket_peer_key(fd):
    dup_sock = _open_socket_fd(fd)
    if dup_sock is None:
        return None
    try:
        try:
            peer = dup_sock.getpeername()
        except (OSError, ValueError):
            return None
        try:
            fam = int(dup_sock.family)
        except (OSError, AttributeError, TypeError, ValueError):
            fam = -1
        return (fam, peer)
    finally:
        try:
            dup_sock.close()
        except OSError:
            pass


def _snapshot_inherited_sockets():
    """(st_dev, st_ino) of connected sockets open right now. Called once, at import.

    Every socket inode is recorded, not only connected ones: a later connect
    on an inherited fd is still the harness's socket.
    """
    fd_dir = _fd_dir()
    if not fd_dir:
        return
    _enter_hook()
    try:
        for fd in _iter_fd_numbers(fd_dir):
            ident = _socket_stat(fd)
            if ident is None:
                continue
            if ident != (0, 0):
                _INHERITED_SOCKET_IDS.add(ident)
            else:
                _INHERITED_ZERO_INO_FDS.add(fd)
                if fd <= 2:
                    pk = _socket_peer_key(fd)
                    if pk is not None:
                        _INHERITED_ZERO_INO_PEERS.add(pk)
    finally:
        _leave_hook()


def _new_connected_sockets():
    """Connected sockets opened after plugin import, ignoring fds 0–2.

    A dup of an inherited socket (pytest saves stdin with os.dup(0)) shares
    its (st_dev, st_ino), so it is ignored too. A socket a conftest or plugin
    opens after this module is imported has a new inode and still counts.
    """
    fd_dir = _fd_dir()
    if not fd_dir:
        return []
    found = []
    _enter_hook()
    try:
        for fd in _iter_fd_numbers(fd_dir):
            if fd <= 2:
                continue
            ident = _socket_stat(fd)
            if ident is None:
                continue
            if ident != (0, 0):
                if ident in _INHERITED_SOCKET_IDS:
                    continue
            else:
                if fd in _INHERITED_ZERO_INO_FDS:
                    continue
                if _INHERITED_ZERO_INO_PEERS:
                    pk = _socket_peer_key(fd)
                    if pk is not None and pk in _INHERITED_ZERO_INO_PEERS:
                        continue
            desc = _describe_connected_socket(fd)
            if desc is not None:
                found.append(desc)
    finally:
        _leave_hook()
    return found


def _non_main_thread_names():
    names = []
    for th in threading.enumerate():
        if th is threading.main_thread():
            continue
        name = th.name or "?"
        names.append(name)
    return names


def _zygote_fallback_reason(thread_names, sockets):
    parts = []
    if thread_names:
        parts.append("threads: %s" % ", ".join(thread_names))
    elif threading.active_count() > 1:
        parts.append("threads: %d" % threading.active_count())
    if sockets:
        parts.append("sockets: %s" % "; ".join(sockets))
    if not parts:
        return "unknown"
    return "; ".join(parts)


# At import, before pytest loads conftest or any test. A socket opened after
# this — by a conftest, a later plugin, or a fixture — still forces fallback.
_snapshot_inherited_sockets()


class _WorkerIDFallback:
    @pytest.fixture(scope="session")
    def worker_id(self):
        return _raw_env("PYTEST_XDIST_WORKER", "master")


class _ParentSummaryGuard:
    @pytest.hookimpl(hookwrapper=True, tryfirst=True)
    def pytest_sessionfinish(self, session, exitstatus):
        if _IS_CHILD[0]:
            _CHILD_PRE_SF_WARN_COUNT[0] = len(_CHILD_WARNINGS)
            outcome = yield
            _flush_child_extra_warnings(session)
            outcome.get_result()
            return
        _IN_PARENT_POSTFORK[0] = True
        outcome = yield
        if outcome.excinfo is not None and getattr(session.config, "_ptc_parent_summary_phase", False):
            exc_type, exc_val, _ = outcome.excinfo
            sys.stderr.write("ptc: warning: terminal summary failed: %s: %s\n" % (exc_type.__name__, exc_val))
            sys.stderr.flush()
            outcome.force_result(None)


@pytest.hookimpl(tryfirst=True)
def pytest_sessionstart(session):
    if not _IS_CHILD[0] and (_raw_env("PTC_REPORT_ONLY") == "1" or _FUSED_REPORT_ONLY[0]):
        session.config.pluginmanager.unregister(name="terminalreporter")


def pytest_configure(config):
    if _PROBE_MODE:
        _ensure_probe_finder_position()
        for arg in list(getattr(config, "args", []) or []):
            if isinstance(arg, str) and arg and not arg.startswith("-") and os.path.isfile(arg):
                _KNOWN_TEST_FILES.add(os.path.realpath(arg))
    if (_discover_mode() == "walk" or _MODE == "fused") and _discover_role() == "":
        # Fork the walk child here. The child resumes inside this same call
        # (fork copies the frame), so the registration below must not run
        # again when the child returns from _discover_spawn_walk.
        _discover_spawn_walk(config)
    _register_discover_walk(config)
    if _raw_env("PTC_REPORT_ONLY") == "1":
        # Pytest starts only to write --junit-xml from cached reports. The
        # terminal reporter would print a session pytest did not run.
        config.pluginmanager.unregister(name="terminalreporter")
    _enter_hook()
    try:
        tf = getattr(config, "_tmp_path_factory", None)
        if tf is not None:
            basetemp = getattr(tf, "_basetemp", None) or getattr(tf, "_given_basetemp", None)
            if basetemp:
                _IGNORED_PREFIXES.append(os.path.realpath(str(basetemp)))
            else:
                try:
                    bt = tf.getbasetemp()
                    if bt:
                        _IGNORED_PREFIXES.append(os.path.realpath(str(bt)))
                except Exception:
                    pass
    finally:
        _leave_hook()
    _sync_subproc_ignored_prefixes()

    if not config.pluginmanager.hasplugin("xdist"):
        config.pluginmanager.register(_WorkerIDFallback(), "ptc_worker_id")
    if not _IS_CHILD[0] and not config.pluginmanager.hasplugin("ptc_summary_guard"):
        config.pluginmanager.register(_ParentSummaryGuard(), "ptc_summary_guard")


def _is_module_collector(collector):
    if hasattr(pytest, "Package") and isinstance(collector, pytest.Package):
        return False
    if hasattr(pytest, "Directory") and isinstance(collector, pytest.Directory):
        return False
    return isinstance(collector, pytest.Module) or (
        collector.__class__.__name__ == "Module" and hasattr(collector, "path")
    )


def pytest_collectstart(collector):
    if _is_module_collector(collector):
        f = os.path.realpath(str(collector.path))
        if _PROBE_MODE:
            _KNOWN_TEST_FILES.add(f)
        _COLLECT_STACK.append((collector.nodeid, _current_file(), _CURRENT_NODEID[0], set(sys.modules.keys())))
        _set_current_file(f, getattr(collector, "nodeid", None) or None)
        _FILE_T0.setdefault(f, time.perf_counter())
        # A zygote child runs exactly one file and already restarted after
        # the fork. Restarting again here and in pytest_runtest_protocol
        # re-arms the same events for the same file.
        if not _IS_CHILD[0] or _raw_env("PTC_RESTART_PER_FILE") == "1":
            _restart_monitoring()


def pytest_collectreport(report):
    if _IS_CHILD[0]:
        _CHILD_REPORTS.append(("collect", report))
    if getattr(report, "failed", False):
        f = _CHILD_FILE[0] or _current_file()
        if not f and getattr(report, "nodeid", ""):
            rel_part = report.nodeid.split("::", 1)[0]
            f = os.path.realpath(os.path.join(_PROJECT_ROOT, rel_part))
        if f:
            _COLLECT_ERRORS.add(f)
            _FILE_ERRORS.setdefault(f, set()).add("collect:" + (getattr(report, "nodeid", "") or _rel_repo(f)))
    elif getattr(report, "skipped", False):
        nid = getattr(report, "nodeid", "") or ""
        f = _CHILD_FILE[0] or _current_file()
        if not f and nid:
            rel_part = nid.split("::", 1)[0]
            f = os.path.realpath(os.path.join(_PROJECT_ROOT, rel_part))
        if f and nid:
            _COLLECT_SKIPPED.add(f)
            _record_test_outcome(f, report)
    if _COLLECT_STACK and _COLLECT_STACK[-1][0] == report.nodeid:
        _, prev_file, prev_nodeid, prev_mods = _COLLECT_STACK.pop()
        cur_file = _current_file()
        if cur_file:
            ctx = _get_ctx(cur_file)
            for name in set(sys.modules.keys()) - prev_mods:
                mod = sys.modules.get(name)
                fn = getattr(mod, "__file__", None) if mod is not None else None
                if fn:
                    abs_fn = os.path.realpath(fn)
                    if _is_repo_path(abs_fn):
                        ctx["collection_imports"].add(abs_fn)
        _set_current_file(prev_file, prev_nodeid)


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_protocol(item, nextitem):
    f = os.path.realpath(str(item.path))
    prev = _current_file()
    prev_nid = _CURRENT_NODEID[0]
    _set_current_file(f, getattr(item, "nodeid", None) or None)
    _FILE_T0.setdefault(f, time.perf_counter())
    if _LAST_RUN_FILE[0] != f:
        _LAST_RUN_FILE[0] = f
        if not _IS_CHILD[0] or _raw_env("PTC_RESTART_PER_FILE") == "1":
            _restart_monitoring()
    try:
        yield
    finally:
        _set_current_file(prev, prev_nid)


def _normalize_skip_path(raw_path):
    p = _to_path_str(raw_path)
    if not p:
        return ""
    if os.path.isabs(p):
        abs_p = os.path.realpath(p)
        if _is_under(abs_p, _PROJECT_ROOT):
            return os.path.relpath(abs_p, _PROJECT_ROOT).replace(os.sep, "/")
        if _is_under(abs_p, _REPO_ROOT):
            return os.path.relpath(abs_p, _REPO_ROOT).replace(os.sep, "/")
        return p.replace(os.sep, "/")
    return p.replace(os.sep, "/")


def _record_test_outcome(file_path, report):
    tests = _FILE_TESTS.setdefault(file_path, {})
    reasons = _FILE_TEST_REASONS.setdefault(file_path, {})
    locations = _FILE_TEST_LOCATIONS.setdefault(file_path, {})
    prev = tests.get(report.nodeid)
    if report.outcome == "failed":
        if getattr(report, "when", "call") == "call":
            tests[report.nodeid] = "failed"
        else:
            when = getattr(report, "when", "error")
            _FILE_ERRORS.setdefault(file_path, set()).add("%s:%s" % (when, report.nodeid))
    elif hasattr(report, "wasxfail"):
        if prev != "failed":
            tests[report.nodeid] = "xpassed" if report.outcome == "passed" else "xfailed"
            reason = getattr(report, "wasxfail", "")
            if reason:
                reasons[report.nodeid] = str(reason)
    elif report.outcome == "skipped":
        if prev != "failed":
            tests[report.nodeid] = "skipped"
            lr = getattr(report, "longrepr", None)
            if isinstance(lr, (tuple, list)) and len(lr) >= 3:
                if lr[2]:
                    reasons[report.nodeid] = str(lr[2])
                skip_path = _normalize_skip_path(lr[0])
                skip_lineno = _to_int_or_none(lr[1])
                if not isinstance(skip_lineno, int) or isinstance(skip_lineno, bool) or skip_lineno <= 0:
                    skip_lineno = None
                if skip_path or skip_lineno is not None:
                    loc = {}
                    if skip_path:
                        loc["path"] = skip_path
                    if skip_lineno is not None:
                        loc["lineno"] = skip_lineno
                    locations[report.nodeid] = loc
    elif report.when == "call" and report.outcome == "passed":
        if prev is None:
            tests[report.nodeid] = "passed"


def pytest_runtest_logstart(nodeid, location):
    if _IS_CHILD[0]:
        _CHILD_REPORTS.append(("logstart", {"nodeid": nodeid, "location": list(location)}))


def pytest_runtest_logfinish(nodeid, location):
    if _IS_CHILD[0]:
        _CHILD_REPORTS.append(("logfinish", {"nodeid": nodeid, "location": list(location)}))


def pytest_runtest_logreport(report):
    if _IS_CHILD[0]:
        _CHILD_REPORTS.append(("log", report))
    if _CHILD_FILE[0]:
        f = _CHILD_FILE[0]
    elif _current_file():
        f = _current_file()
    else:
        rel_part = report.nodeid.split("::", 1)[0]
        f = os.path.realpath(os.path.join(_PROJECT_ROOT, rel_part))
    if report.when == "call" or report.outcome != "passed":
        _record_test_outcome(f, report)
    if report.when == "teardown":
        t0 = _FILE_T0.get(f)
        if t0 is not None:
            _FILE_DURATIONS[f] = time.perf_counter() - t0


def pytest_collection_finish(session):
    if (_discover_mode() == "walk" or _MODE == "fused") and _discover_role() == "walk":
        try:
            _discover_walk_finish()
        except Exception as exc:
            try:
                _write_discover_paths({
                    "ok": False,
                    "error": "walk raised: %s: %s" % (type(exc).__name__, exc),
                    "paths": [],
                })
            except Exception:
                pass
        os._exit(0)
    if _discover_mode() == "walk" and _discover_role() == "chunk":
        # Do not exit here. pytest prints the collection report after
        # this hook, into the capture files. sessionfinish reads those
        # files and exits. Exiting here leaves only the longrepr.
        return
    for item in session.items:
        f = os.path.realpath(str(item.path))
        _EXPECTED_BY_FILE.setdefault(f, []).append(item.nodeid)


def _format_file_output(rel_file, tests, expected_nodeids, raw_stdout):
    marks = []
    ordered = expected_nodeids if expected_nodeids else sorted(tests.keys())
    for nid in ordered:
        out = tests.get(nid)
        if out == "passed":
            marks.append(".")
        elif out == "skipped":
            marks.append("s")
        elif out == "xfailed":
            marks.append("x")
        elif out == "xpassed":
            marks.append("X")
        elif out == "failed":
            marks.append("F")
    line = "%s %s" % (rel_file, "".join(marks)) if marks else rel_file
    if raw_stdout:
        if not raw_stdout.endswith("\n"):
            raw_stdout += "\n"
        return raw_stdout + line
    return line


def _record_untraced_evidence(ctx, detail):
    spawns = list(ctx.get("python_spawn_ev") or ())
    if spawns:
        for sp in spawns:
            _add_evidence(ctx, {
                "reason": "subprocess.untraced",
                "nodeid": sp.get("nodeid") or "",
                "executable": sp.get("executable") or "",
                "args": list(sp.get("args") or ()),
                "detail": detail,
            })
    else:
        _add_evidence(ctx, {
            "reason": "subprocess.untraced",
            "detail": detail,
        })


def _reconcile_subprocs(file_path):
    """Verify every Python subprocess spawn wrote both a start marker and done record,
    and merge its traced inputs (or fail closed to uncacheable)."""
    ctx = _get_ctx(file_path)
    if ctx.get("reconciled"):
        return
    ctx["reconciled"] = True
    parent_spawns = ctx.get("python_spawns", 0)
    slug_prefix = _slug(file_path) + "."
    starts = set()
    dones = {}
    if _SUBPROC_DIR and os.path.isdir(_SUBPROC_DIR):
        _enter_hook()
        try:
            for name in os.listdir(_SUBPROC_DIR):
                if not name.startswith(slug_prefix):
                    continue
                full = os.path.join(_SUBPROC_DIR, name)
                rest = name[len(slug_prefix):]
                if rest.endswith(".start"):
                    tok = rest[:-len(".start")]
                    starts.add(tok)
                    try:
                        os.remove(full)
                    except OSError:
                        pass
                elif rest.endswith(".done.json"):
                    tok = rest[:-len(".done.json")]
                    try:
                        with open(full, "r", encoding="utf-8") as fh:
                            dones[tok] = json.load(fh)
                    except Exception:
                        dones[tok] = None
                    try:
                        os.remove(full)
                    except OSError:
                        pass
        finally:
            _leave_hook()

    if parent_spawns == 0 and not starts and not dones:
        return

    rel_expected = _rel_repo(file_path)
    for rec in dones.values():
        if not isinstance(rec, dict) or rec.get("file") != rel_expected:
            continue
        with _CTX_LOCK:
            for bp in rec.get("boundPorts") or ():
                if isinstance(bp, int) and not isinstance(bp, bool) and bp > 0:
                    ctx.setdefault("bound_ports", set()).add(bp)
            for bu in rec.get("boundUnix") or ():
                if isinstance(bu, str) and bu:
                    ctx.setdefault("bound_unix", set()).add(bu)
            sp_list = ctx.setdefault("python_spawn_ev", [])
            for sp in rec.get("pythonSpawnDetails") or ():
                if len(sp_list) >= _MAX_EVIDENCE:
                    break
                if isinstance(sp, dict):
                    sp_list.append(sp)

    if len(starts) != len(dones) or starts != set(dones.keys()):
        ctx["uncacheable"].add("subprocess.untraced")
        _record_untraced_evidence(ctx, "%d python subprocess(es) started, %d finished" % (len(starts), len(dones)))
        return

    total_expected = parent_spawns
    for rec in dones.values():
        if not isinstance(rec, dict) or rec.get("file") != rel_expected:
            ctx["uncacheable"].add("subprocess.untraced")
            _record_untraced_evidence(ctx, "invalid or mismatched subprocess trace record")
            return
        total_expected += int(rec.get("pythonSpawns", 0))

    if len(dones) != total_expected:
        ctx["uncacheable"].add("subprocess.untraced")
        _record_untraced_evidence(ctx, "expected %d traced python subprocess(es), got %d" % (total_expected, len(dones)))
        return

    for rec in dones.values():
        reasons = rec.get("uncacheableReasons") or []
        if reasons:
            ctx["uncacheable"].update(str(r) for r in reasons if r)
        for ev in rec.get("uncacheableEvidence") or ():
            if isinstance(ev, dict) and ev.get("reason"):
                _add_evidence(ctx, ev)
        for rel_out in rec.get("outputs") or []:
            if isinstance(rel_out, str) and rel_out:
                ctx["outputs"].add(os.path.realpath(os.path.join(_REPO_ROOT, rel_out)))
        for rel_read in rec.get("reads") or []:
            if isinstance(rel_read, str) and rel_read:
                abs_read = os.path.realpath(os.path.join(_REPO_ROOT, rel_read))
                if abs_read not in ctx["outputs"]:
                    ctx["reads"].add(abs_read)
        for env_k in rec.get("envReads") or []:
            if isinstance(env_k, str) and env_k:
                ctx["env_reads"].add(env_k)
        for cp in rec.get("closedPorts") or []:
            if isinstance(cp, str) and cp:
                ctx.setdefault("closed_ports", set()).add(cp)
        for uh in rec.get("unresolvedHosts") or []:
            if isinstance(uh, str) and uh:
                ctx.setdefault("unresolved", set()).add(uh)
        for mod_rel in rec.get("importedModules") or []:
            if isinstance(mod_rel, str) and mod_rel:
                ctx.setdefault("subproc_imports", set()).add(mod_rel)


def _finish_file_inputs(file_path):
    """Probe every loopback address this file tried and reconcile Python subprocesses."""
    if not file_path:
        return
    ctx = _get_ctx(file_path)
    _reconcile_subprocs(file_path)
    _probe_recorded(ctx)
    _finalize_socket_evidence(ctx)


def _build_file_record(file_path, raw_stdout="", shared=False):
    if _PROBE_MODE:
        _flush_probes(file_path)
    _finish_file_inputs(file_path)
    ctx = _snapshot_ctx(file_path)
    reads = ctx.get("reads", set())
    outputs = ctx.get("outputs", set())
    reads -= outputs
    col_imports = ctx.get("collection_imports", set())
    tests = _FILE_TESTS.get(file_path, {})
    expected = _EXPECTED_BY_FILE.get(file_path, [])
    dur_ms = int((_FILE_DURATIONS.get(file_path, 0.0)) * 1000)
    if _CHILD_FILE[0] == file_path and _CHILD_T0[0] > 0:
        dur_ms = max(dur_ms, int((time.perf_counter() - _CHILD_T0[0]) * 1000))
    rel = _rel_repo(file_path)
    rec = {
        "file": rel,
        "absFile": file_path,
        "tests": tests,
        "testReasons": _FILE_TEST_REASONS.get(file_path, {}),
        "testLocations": _FILE_TEST_LOCATIONS.get(file_path, {}),
        "expectedNodeids": expected,
        "errors": sorted(_FILE_ERRORS.get(file_path, set())),
        "crashed": False,
        "durationMs": dur_ms,
        "output": _format_file_output(rel, tests, expected, raw_stdout),
        "collectionImports": sorted(_rel_repo(p) for p in col_imports if _is_repo_path(p)),
        "subprocImports": sorted(ctx.get("subproc_imports", set())),
        "executedFuncs": [
            {"file": fn, "firstLineno": ln, "qualname": qn}
            for (fn, ln, qn) in sorted(ctx.get("executed_funcs", set()))
        ],
        "reads": sorted(_rel_repo(p) for p in reads if _is_repo_path(p)),
        "outputs": sorted(_rel_repo(p) for p in outputs if _is_repo_path(p)),
        "closedPorts": sorted(ctx.get("closed_ports", set())),
        "unresolvedHosts": sorted(ctx.get("unresolved", set())),
        "envReads": sorted(ctx.get("env_reads", set())),
        "uncacheableReasons": sorted(ctx.get("uncacheable", set())),
        "uncacheableEvidence": _clean_evidence_list(ctx.get("evidence", ())),
        "staticOnly": _STATIC_ONLY,
        "sharedProcess": shared,
        "collectedCount": len(expected),
        "collectSkipped": file_path in _COLLECT_SKIPPED,
        "collectError": file_path in _COLLECT_ERRORS,
        "warnings": list(_FILE_WARNINGS.get(file_path, ())),
    }
    if _PROBE_MODE:
        rec["probeMode"] = True
        rec["instrumentedFiles"] = sorted(_INSTRUMENTED_FILES)
    return rec


def _serialize_warning_report(wr, config):
    loc = ""
    if config is not None:
        try:
            loc = wr.get_location(config) or ""
        except Exception:
            loc = ""
    fsloc = getattr(wr, "fslocation", None)
    filename = str(fsloc[0]) if fsloc and len(fsloc) >= 2 else ""
    lineno = _to_int_or_none(fsloc[1]) if fsloc and len(fsloc) >= 2 else 0
    if not isinstance(lineno, int) or isinstance(lineno, bool) or lineno < 0:
        lineno = 0
    out = {
        "location": str(loc),
        "message": str(getattr(wr, "message", "") or ""),
    }
    nodeid = getattr(wr, "nodeid", None) or ""
    if nodeid:
        out["nodeid"] = str(nodeid)
    if filename:
        out["filename"] = filename
    if lineno > 0:
        out["lineno"] = lineno
    return out


def _make_warning_report(item):
    if not isinstance(item, dict):
        return None
    try:
        from _pytest.terminal import WarningReport
    except Exception:
        return None
    msg = str(item.get("message") or "")
    nodeid = item.get("nodeid") or None
    filename = item.get("filename") or ""
    lineno = _to_int_or_none(item.get("lineno"))
    fslocation = (filename, lineno) if filename and isinstance(lineno, int) else None
    return WarningReport(message=msg, nodeid=nodeid, fslocation=fslocation)


def _add_warning_to_tr(tr, wr):
    if tr is None or wr is None:
        return
    if hasattr(tr, "_add_stats"):
        tr._add_stats("warnings", [wr])
    else:
        tr.stats.setdefault("warnings", []).append(wr)


def _warning_dedup_key(w):
    if not isinstance(w, dict):
        return ("", "", 0)
    return (str(w.get("message") or ""), str(w.get("filename") or ""), int(w.get("lineno") or 0))


def _finalize_shared_warning(w, config):
    wr = _make_warning_report(w)
    if wr is not None:
        out = _serialize_warning_report(wr, config)
    else:
        out = dict(w)
    if isinstance(w, dict) and w.get("childConfig"):
        out["childConfig"] = True
    return out


def _flush_child_extra_warnings(session):
    if not _IS_CHILD[0]:
        return
    if len(_CHILD_WARNINGS) <= _CHILD_WRITTEN_WARN_COUNT[0]:
        return
    new_items = _CHILD_WARNINGS[_CHILD_WRITTEN_WARN_COUNT[0]:]
    _CHILD_WRITTEN_WARN_COUNT[0] = len(_CHILD_WARNINGS)
    new_wdicts = [_finalize_shared_warning(w, session.config) for w in new_items]
    f = _CHILD_FILE[0]
    if f and new_wdicts:
        _FILE_WARNINGS.setdefault(f, []).extend(new_wdicts)
    for wd in new_wdicts:
        _CHILD_REPORTS.append(("warning", wd))
    rep_path = getattr(session.config, "_ptc_rep_path", "")
    if rep_path and new_wdicts:
        try:
            with open(rep_path, "a", encoding="utf-8") as fh:
                for wd in new_wdicts:
                    fh.write(json.dumps({"kind": "warning", "data": wd}) + "\n")
        except OSError:
            pass
    if f and _RECORD_DIR:
        rec = _build_file_record(f, raw_stdout=_CHILD_RAW_STDOUT[0], shared=False)
        _write_json(os.path.join(_RECORD_DIR, "%s-%d.json" % (_slug(f), os.getpid())), rec)


def _flush_pending_child_config_warnings(config):
    if _IS_CHILD[0] or not _PENDING_CHILD_CONFIG_WARNINGS:
        return
    tr = config.pluginmanager.getplugin("terminalreporter")
    parent_cfg_keys = {
        _warning_dedup_key(_finalize_shared_warning(w, config))
        for w in _PARENT_POSTFORK_CONFIG_WARNINGS
    }
    for wdata in _PENDING_CHILD_CONFIG_WARNINGS:
        if _warning_dedup_key(wdata) in parent_cfg_keys:
            continue
        if tr is not None:
            wr = _make_warning_report(wdata)
            if wr is not None:
                _add_warning_to_tr(tr, wr)
    _PENDING_CHILD_CONFIG_WARNINGS.clear()


def _warning_file_from_nodeid(nodeid):
    if not nodeid:
        return None
    rel_part = str(nodeid).split("::", 1)[0]
    if not rel_part:
        return None
    cand = os.path.realpath(os.path.join(_PROJECT_ROOT, rel_part))
    if os.path.isfile(cand):
        return cand
    return None


def pytest_warning_recorded(warning_message, when, nodeid, location):
    role = _discover_role()
    if role == "walk":
        return
    try:
        from _pytest.warnings import warning_record_to_str
        msg = warning_record_to_str(warning_message)
    except Exception:
        cat = getattr(warning_message, "category", None)
        cat_name = getattr(cat, "__name__", "Warning") if cat is not None else "Warning"
        msg = "%s: %s\n" % (cat_name, getattr(warning_message, "message", ""))
    filename = str(getattr(warning_message, "filename", "") or "")
    lineno = _to_int_or_none(getattr(warning_message, "lineno", 0))
    if not isinstance(lineno, int) or isinstance(lineno, bool) or lineno < 0:
        lineno = 0
    w = {
        "message": msg,
        "nodeid": str(nodeid or ""),
        "filename": filename,
        "lineno": lineno,
    }
    if role == "chunk":
        w["_file"] = _current_file() or _warning_file_from_nodeid(nodeid) or ""
        _CHUNK_WARNINGS.append(w)
        return
    if _IS_CHILD[0]:
        if when == "config":
            w["childConfig"] = True
        _CHILD_WARNINGS.append(w)
        return
    target_file = None
    if when != "config" and (_MODE == "shared" or _SHARED_FALLBACK[0]):
        target_file = _current_file() or _warning_file_from_nodeid(nodeid)
    if target_file:
        _FILE_WARNINGS.setdefault(target_file, []).append(w)
    else:
        _SHARED_SESSION_WARNINGS.append(w)
        if _IN_PARENT_POSTFORK[0] and when == "config":
            _PARENT_POSTFORK_CONFIG_WARNINGS.append(w)


def _write_json(path, obj):
    tmp = path + ".tmp.%d" % os.getpid()
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(obj, fh)
    os.replace(tmp, path)


def _make_collect_error_report(nodeid, msg):
    try:
        from _pytest.reports import CollectReport
    except ImportError:
        CollectReport = getattr(pytest, "CollectReport", None)
    if CollectReport is not None:
        return CollectReport(nodeid=nodeid, outcome="failed", longrepr=msg, result=[])
    return None


def _discover_mode():
    return _raw_env("PTC_DISCOVER_MODE", "")


def _discover_role():
    """Who this process is inside a discover run.

    Read once, at plugin import. A child sets PTC_DISCOVER_ROLE in the
    environment before it returns to pytest, but this function must not
    re-read that environment: the parent forked after import, so each child
    keeps the role it had when it was created. The parent is "".
    """
    return _DISCOVER_ROLE


# Captured at import. The parent is "". A walk child is exec-free, so its
# role is set by the assignment in the child, before it returns into the
# parent's pytest_configure frame. That assignment is the child's role for
# the rest of its life; reading the environment again would race the
# parent's next fork, which sets the variable for the next child.
_DISCOVER_ROLE = os.environ.get("PTC_DISCOVER_ROLE", "")
# Set before the first register, in this process only. The walk child
# resumes inside the parent's pytest_configure after the fork, which would
# register the same name a second time. The flag and the has_plugin check
# make that second reach a no-op.
_DISCOVER_WALK_REGISTERED = [False]


_WALK_CONFTEST_NAMES = frozenset({
    "pytest_ignore_collect",
    "pytest_collect_directory",
    "pytest_collect_file",
    "pytest_pycollect_makemodule",
    "pytest_collectstart",
    "pytest_collectreport",
    "pytest_make_collect_report",
    "pytest_collection",
    "pytest_configure",
    "collect_ignore",
    "collect_ignore_glob",
    "pytest_plugins",
})


def _conftest_may_affect_collection(conftestpath):
    """Return True when conftestpath may define, assign, or import collection hooks.

    Walk children skip importing subdirectory conftest.py files that only
    provide fixtures (or item-only hooks like pytest_collection_modifyitems,
    which run in the chunk children), avoiding importing the application during
    the path walk. Any conftest defining directory/file collection hooks,
    ignore lists, plugins, star imports, or syntax errors falls back to normal
    import.
    """
    try:
        with open(str(conftestpath), "r", encoding="utf-8") as fh:
            src = fh.read()
    except Exception:
        return True
    try:
        tree = ast.parse(src, filename=str(conftestpath))
    except SyntaxError:
        return True
    for node in ast.walk(tree):
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
            if node.name in _WALK_CONFTEST_NAMES:
                return True
        elif isinstance(node, ast.Name):
            if node.id in _WALK_CONFTEST_NAMES:
                return True
        elif isinstance(node, ast.Attribute):
            if node.attr in _WALK_CONFTEST_NAMES:
                return True
        elif isinstance(node, ast.ImportFrom):
            for alias in node.names:
                if alias.name == "*" or alias.name in _WALK_CONFTEST_NAMES:
                    return True
                if alias.asname and alias.asname in _WALK_CONFTEST_NAMES:
                    return True
        elif isinstance(node, ast.Import):
            for alias in node.names:
                if alias.asname and alias.asname in _WALK_CONFTEST_NAMES:
                    return True
    return False


def _install_walk_conftest_filter(config):
    """Skip importing fixture-only subdirectory conftest.py files in the walk child."""
    pm = getattr(config, "pluginmanager", None)
    if pm is None:
        return
    orig_importconftest = getattr(pm, "_importconftest", None)
    if not callable(orig_importconftest):
        return
    if not hasattr(pm, "_conftest_plugins") or not hasattr(pm, "_dirpath2confmods"):
        return
    if getattr(pm, "_ptc_walk_importconftest_installed", False):
        return

    def _ptc_walk_importconftest(conftestpath, *args, **kwargs):
        key = str(conftestpath)
        existing = pm.get_plugin(key)
        if existing is not None:
            return existing
        if _conftest_may_affect_collection(conftestpath):
            return orig_importconftest(conftestpath, *args, **kwargs)
        mod = types.ModuleType("ptc_stub_conftest")
        mod.__file__ = key
        pm._conftest_plugins.add(mod)
        dirpath = getattr(conftestpath, "parent", None)
        if dirpath is not None and dirpath in pm._dirpath2confmods:
            for path, mods in pm._dirpath2confmods.items():
                if dirpath in path.parents or path == dirpath:
                    if mod not in mods:
                        mods.append(mod)
        pm.register(mod, name=key)
        return mod

    pm._importconftest = _ptc_walk_importconftest
    pm._ptc_walk_importconftest_installed = True


def _register_discover_walk(config):
    """Register the module-suppressing hook once per process.

    Only the walk child collects with it. The parent and a chunk child
    must not. A second call in the same process (the child returning into
    the frame it was forked from) does not register again.
    """
    if (_discover_mode() != "walk" and _MODE != "fused") or _discover_role() != "walk":
        return
    if _DISCOVER_WALK_REGISTERED[0]:
        return
    pm = config.pluginmanager
    if pm.hasplugin("ptc_discover_walk"):
        _DISCOVER_WALK_REGISTERED[0] = True
        return
    _DISCOVER_WALK_REGISTERED[0] = True
    _install_walk_conftest_filter(config)
    pm.register(_DiscoverWalk(), "ptc_discover_walk")


# The walk child records a module path here instead of importing it.
_DISCOVER_WALK_ERROR = [""]
_DISCOVER_SUPPRESS = [True]


class _DiscoverWalk:
    """Stop Module collectors before they import.

    Directory collectors, python_files, norecursedirs, testpaths and
    pytest_ignore_collect have already run by the time pytest asks a Module
    for its children. Returning an empty passed report directly from a
    firstresult tryfirst hookimpl stops pytest_make_collect_report before
    collector.collect() runs, so test modules are never imported during the walk.
    """

    @pytest.hookimpl(tryfirst=True)
    def pytest_make_collect_report(self, collector):
        if not _DISCOVER_SUPPRESS[0] or not _is_module_collector(collector):
            return None
        path = ""
        try:
            path = os.path.realpath(str(collector.path))
        except Exception:
            path = ""
        # An empty path is a doubt: let pytest collect the node itself.
        if not path:
            return None
        rep = _empty_collect_report(collector)
        if rep is None:
            return None
        _DISCOVER_PATHS.append(path)
        return rep


_DISCOVER_PATHS = []


def _empty_collect_report(collector):
    try:
        from _pytest.reports import CollectReport
    except ImportError:
        CollectReport = getattr(pytest, "CollectReport", None)
    if CollectReport is None:
        return None
    try:
        nodeid = collector.nodeid
    except Exception:
        return None
    try:
        return CollectReport(nodeid=nodeid, outcome="passed", longrepr=None, result=[])
    except TypeError:
        try:
            return CollectReport(nodeid, "passed", None, [])
        except Exception:
            return None
    except Exception:
        return None


def _write_discover_result(obj):
    path = _raw_env("PTC_DISCOVER_OUT", "")
    if not path:
        raise RuntimeError("PTC_DISCOVER_OUT is empty")
    _write_json(path, obj)


def _write_discover_paths(obj):
    path = _raw_env("PTC_DISCOVER_PATHS_OUT", "")
    if not path:
        raise RuntimeError("PTC_DISCOVER_PATHS_OUT is empty")
    _write_json(path, obj)


def _read_discover_paths():
    path = _raw_env("PTC_DISCOVER_PATHS_OUT", "")
    if not path or not os.path.exists(path):
        return None
    with open(path, "r", encoding="utf-8") as fh:
        rec = json.load(fh)
    if not isinstance(rec, dict):
        return None
    return rec


def _discover_walk_finish():
    """The walk child writes the ordered module paths and exits.

    It never imports those modules. The parent, which has not collected, is
    the process that forks the chunk children.
    """
    if _DISCOVER_WALK_ERROR[0]:
        _write_discover_paths({
            "ok": False,
            "error": "walk: " + _DISCOVER_WALK_ERROR[0],
            "paths": [],
        })
        return
    seen = set()
    ordered = []
    for p in _DISCOVER_PATHS:
        if p in seen:
            continue
        seen.add(p)
        ordered.append(p)
    _write_discover_paths({"ok": True, "error": "", "paths": ordered})


def _discover_chunk_finish(session):
    """One chunk child, after pytest collected its args for real.

    session.items are the selected items. A failed collect report is a
    collection error, pinned to the path pytest named. The child writes that
    and exits; it does not run tests. Stdout and stderr were dup'd onto the
    chunk's capture files by the parent, the same way a zygote child captures.
    """
    wanted = []
    for arg in list(getattr(session.config, "args", []) or []):
        text = str(arg)
        if not text or text.startswith("-"):
            continue
        wanted.append(os.path.realpath(text))
    errored = set()
    collect_skipped = set()
    error_text = []
    for report in _CHILD_REPORTS:
        if not isinstance(report, tuple) or len(report) < 2 or report[0] != "collect":
            continue
        rep = report[1]
        is_failed = bool(getattr(rep, "failed", False))
        is_skipped = bool(getattr(rep, "skipped", False))
        if not is_failed and not is_skipped:
            continue
        nodeid = getattr(rep, "nodeid", "") or ""
        longrepr = getattr(rep, "longrepr", None)
        if is_failed and longrepr:
            error_text.append(str(longrepr))
        rel = nodeid.split("::", 1)[0]
        path = ""
        if rel:
            try:
                path = os.path.realpath(rel)
            except Exception:
                path = ""
        if path:
            if is_failed:
                errored.add(path)
            elif is_skipped:
                collect_skipped.add(path)
    selected = {}
    for item in list(getattr(session, "items", []) or []):
        try:
            path = os.path.realpath(str(item.path))
        except Exception:
            continue
        selected[path] = selected.get(path, 0) + 1
    # A path pytest collected under a relative form still counts. Match the
    # wanted realpath, then a unique basename.
    by_base = {}
    for p in wanted:
        by_base.setdefault(os.path.basename(p), []).append(p)
    files = []
    seen = set()
    for p in wanted:
        seen.add(p)
        files.append({
            "path": p,
            "selected": int(selected.get(p, 0)),
            "error": p in errored,
            "collect_skipped": p in collect_skipped,
        })
    for path, count in selected.items():
        if path in seen:
            continue
        cands = by_base.get(os.path.basename(path)) or []
        if len(cands) == 1 and cands[0] not in seen:
            for row in files:
                if row["path"] == cands[0]:
                    row["selected"] = int(count)
        else:
            files.append({"path": path, "selected": int(count), "error": path in errored, "collect_skipped": path in collect_skipped})
    for path in collect_skipped:
        if path in seen or path in selected:
            continue
        files.append({"path": path, "selected": 0, "error": path in errored, "collect_skipped": True})
    for path in errored:
        if path in seen:
            continue
        files.append({"path": path, "selected": 0, "error": True})
    _chunk_warn_by_file = {}
    if _CHUNK_WARNINGS:
        uncollected_paths = {
            row["path"]
            for row in files
            if int(row.get("selected", 0)) == 0 and not row.get("error") and not row.get("collect_skipped")
        }
        if uncollected_paths:
            for cw in _CHUNK_WARNINGS:
                wf = cw.get("_file") or _warning_file_from_nodeid(cw.get("nodeid") or "")
                if not wf and cw.get("filename"):
                    try:
                        cand = os.path.realpath(cw["filename"])
                        if cand in uncollected_paths:
                            wf = cand
                    except Exception:
                        wf = None
                if wf and wf in uncollected_paths:
                    clean_w = {k: v for k, v in cw.items() if k != "_file"}
                    _chunk_warn_by_file.setdefault(wf, []).append(_finalize_shared_warning(clean_w, session.config))
        for row in files:
            wlist = _chunk_warn_by_file.get(row["path"])
            if wlist:
                row["warnings"] = wlist
    out_path = getattr(session.config, "_ptc_out_path", "")
    err_path = getattr(session.config, "_ptc_err_path", "")
    _tr_chunk = session.config.pluginmanager.getplugin("terminalreporter")
    _chunk_warn_count = 0
    if _tr_chunk is not None:
        _chunk_warn_count = len(_tr_chunk.stats.get("warnings", []))
        if errored and _chunk_warn_count > 0:
            try:
                _tr_chunk.summary_warnings()
                sys.stdout.flush()
            except Exception:
                pass
    # pytest's own collection report is what a serial --collect-only prints.
    # The longrepr is the same text that report already contains; writing it
    # beside the report makes the last line "E   RuntimeError: ..." instead
    # of pytest's "Interrupted: N errors during collection".
    captured_out = _read_text(out_path) if out_path else ""
    captured_err = _read_text(err_path) if err_path else ""
    if not captured_out and not captured_err:
        captured_err = "\n".join(error_text)
    _write_discover_result({
        "ok": True,
        "error": "",
        "files": files,
        "stdout": captured_out,
        "stderr": captured_err,
        "warnings": _chunk_warn_count,
    })
    os._exit(0)


def _read_text(path):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as fh:
            return fh.read()
    except Exception:
        return ""


def _discover_spawn_walk(config):
    """Fork the walk child from inside pytest_configure, before plugins finish loading.

    pytest_configure runs once per process. A child forked later would
    inherit "hook not registered" and would import every test module. The
    child registers the hook and returns into the rest of pytest_configure;
    the parent waits here and keeps the path list for pytest_collection.
    """
    global _DISCOVER_ROLE
    threads = threading.active_count()
    new_socks = _new_connected_sockets()
    if threads > 1 or new_socks:
        reason = _zygote_fallback_reason(
            _non_main_thread_names() if threads > 1 else [], new_socks,
        )
        config._ptc_discover_paths = {"ok": False, "error": "fork unsafe: " + reason, "paths": []}
        return
    if not _raw_env("PTC_DISCOVER_PATHS_OUT", ""):
        config._ptc_discover_paths = {"ok": False, "error": "no paths file", "paths": []}
        return
    sys.stdout.flush()
    sys.stderr.flush()
    _INTERNAL_FORK[0] = True
    walk_pid = os.fork()
    _INTERNAL_FORK[0] = False
    if walk_pid == 0:
        _IS_CHILD[0] = True
        _DISCOVER_ROLE = "walk"
        os.environ["PTC_DISCOVER_ROLE"] = "walk"
        for _fd_env in ("PTC_FUSED_IN_FD", "PTC_FUSED_OUT_FD"):
            _fd_val = _raw_env(_fd_env, "")
            if _fd_val:
                try:
                    os.close(int(_fd_val))
                except (OSError, ValueError):
                    pass
        # Do not call pytest_configure again: the parent is still inside it,
        # and a re-entry would fork another walk child. Register once, then
        # return into that frame. The frame's own register is a no-op because
        # the flag is already set. pytest then collects in this child and the
        # finish hook writes the path list and exits.
        try:
            _register_discover_walk(config)
        except Exception as exc:
            try:
                _write_discover_paths({
                    "ok": False,
                    "error": "walk configure: %s: %s" % (type(exc).__name__, exc),
                    "paths": [],
                })
            except Exception:
                pass
            os._exit(1)
        return
    try:
        _wait_child(walk_pid, "walk")
    except Exception as exc:
        config._ptc_discover_paths = {
            "ok": False,
            "error": "walk: %s: %s" % (type(exc).__name__, exc),
            "paths": [],
        }
        return
    rec = _read_discover_paths()
    if not isinstance(rec, dict):
        config._ptc_discover_paths = {"ok": False, "error": "walk wrote no paths", "paths": []}
        return
    config._ptc_discover_paths = rec


def _discover_parent_fork(session):
    """Fork the chunk children from a session that has not collected.

    The walk child already ran, from pytest_configure, and exited. This
    process never collected. It gc.freeze()s and forks one child per chunk
    the way the run zygote forks one child per file. Each chunk child sets
    session.config.args and returns None, so pytest's own collection runs in
    that child. Slot handling, capture files and failure detection are the
    zygote's.
    """
    rec = getattr(session.config, "_ptc_discover_paths", None)
    if not isinstance(rec, dict) or not rec.get("ok"):
        err = rec.get("error") if isinstance(rec, dict) else "walk wrote no paths"
        _write_discover_result({"ok": False, "error": err or "walk failed", "files": []})
        os._exit(0)
    ordered = [p for p in (rec.get("paths") or []) if isinstance(p, str) and p]
    if not ordered:
        _write_discover_result({"ok": True, "error": "", "files": []})
        os._exit(0)

    # Threads or sockets opened while the walk child ran are the parent's
    # too: fork copies them. The same predicate the run zygote uses.
    threads = threading.active_count()
    new_socks = _new_connected_sockets()
    if threads > 1 or new_socks:
        reason = _zygote_fallback_reason(
            _non_main_thread_names() if threads > 1 else [], new_socks,
        )
        _write_discover_result({
            "ok": False,
            "error": "fork unsafe: " + reason,
            "files": [],
        })
        os._exit(0)

    jobs = 1
    try:
        jobs = int(_raw_env("PTC_DISCOVER_JOBS", "1") or "1")
    except ValueError:
        jobs = 1
    if jobs < 1:
        jobs = 1
    if jobs > len(ordered):
        jobs = len(ordered)
    chunks = _contiguous_chunks(ordered, jobs)

    sys.stdout.flush()
    sys.stderr.flush()
    gc.collect()
    gc.freeze()

    out_dir = os.path.dirname(_raw_env("PTC_DISCOVER_OUT", "") or ".")
    # The zygote's slot pool: one child per free slot, reap, reuse the slot.
    free_slots = list(range(len(chunks)))
    queue = list(enumerate(chunks))
    running = {}

    def reap_one():
        pid, status = os.wait()
        slot, child_out, out_path, err_path = running.pop(pid)
        free_slots.append(slot)
        code = os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else (status >> 8)
        if code != 0:
            raise RuntimeError("child pid %d exited %d" % (pid, code))
        if not os.path.exists(child_out):
            raise RuntimeError("child pid %d wrote no result" % pid)
        for path in (out_path, err_path):
            try:
                os.remove(path)
            except OSError:
                pass

    try:
        while queue or running:
            while queue and free_slots:
                i, chunk = queue.pop(0)
                slot = free_slots.pop(0)
                child_out = os.path.join(out_dir, "chunk-%d.json" % i)
                out_path = os.path.join(out_dir, "chunk-%d.out" % i)
                err_path = os.path.join(out_dir, "chunk-%d.err" % i)
                sys.stdout.flush()
                sys.stderr.flush()
                _INTERNAL_FORK[0] = True
                pid = os.fork()
                _INTERNAL_FORK[0] = False
                if pid == 0:
                    _IS_CHILD[0] = True
                    # Nested function. Without global this binds a local and
                    # _discover_role() stays "", so collection_finish never
                    # writes the chunk result.
                    global _DISCOVER_ROLE
                    _DISCOVER_ROLE = "chunk"
                    os.environ["PTC_DISCOVER_ROLE"] = "chunk"
                    os.environ["PTC_DISCOVER_OUT"] = child_out
                    wid = "gw%d" % slot
                    os.environ["PYTEST_XDIST_WORKER"] = wid
                    session.config.workerinput = {"workerid": wid, "workercount": jobs}
                    session.config._ptc_out_path = out_path
                    session.config._ptc_err_path = err_path
                    session.config._ptc_exit = 0
                    session.testsfailed = 0
                    session.testscollected = 0
                    session.shouldstop = False
                    session.shouldfail = False
                    session.items = []
                    out_fd = os.open(out_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
                    err_fd = os.open(err_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
                    os.dup2(out_fd, 1)
                    os.dup2(err_fd, 2)
                    if out_fd > 2:
                        os.close(out_fd)
                    if err_fd > 2:
                        os.close(err_fd)
                    # Keep terminalreporter. A collection error must print the
                    # same session report a serial --collect-only prints.
                    # Unregistering it leaves only the longrepr, whose last
                    # line is "E   RuntimeError: ..." instead of pytest's
                    # "Interrupted: N errors during collection".
                    session.config.args = list(chunk)
                    # pytest_collection in this child sees the chunk role and
                    # returns None, so pytest collects these args itself.
                    return None
                running[pid] = (slot, child_out, out_path, err_path)
            if running:
                reap_one()
    except Exception as exc:
        _write_discover_result({
            "ok": False,
            "error": "chunk: %s: %s" % (type(exc).__name__, exc),
            "files": [],
        })
        os._exit(0)

    by_path = {}
    child_stdout = []
    child_stderr = []
    for i in range(len(chunks)):
        child_out = os.path.join(out_dir, "chunk-%d.json" % i)
        try:
            with open(child_out, "r", encoding="utf-8") as fh:
                rec = json.load(fh)
        except Exception as exc:
            _write_discover_result({
                "ok": False,
                "error": "read chunk %d: %s" % (i, exc),
                "files": [],
            })
            os._exit(0)
        if not isinstance(rec, dict) or not rec.get("ok"):
            _write_discover_result({
                "ok": False,
                "error": "chunk %d: %s" % (i, (rec or {}).get("error") if isinstance(rec, dict) else "bad"),
                "files": [],
                "stdout": (rec or {}).get("stdout", "") if isinstance(rec, dict) else "",
                "stderr": (rec or {}).get("stderr", "") if isinstance(rec, dict) else "",
            })
            os._exit(0)
        if rec.get("stdout"):
            child_stdout.append(rec["stdout"])
        if rec.get("stderr"):
            child_stderr.append(rec["stderr"])
        for row in rec.get("files") or []:
            if isinstance(row, dict) and row.get("path"):
                by_path[row["path"]] = row
    merged = []
    for p in ordered:
        row = by_path.get(p)
        if row is None:
            _write_discover_result({
                "ok": False,
                "error": "missing result for %s" % p,
                "files": [],
            })
            os._exit(0)
        merged.append(row)
    _write_discover_result({
        "ok": True,
        "error": "",
        "files": merged,
        "stdout": "".join(child_stdout),
        "stderr": "".join(child_stderr),
    })
    os._exit(0)


def _wait_child(pid, label):
    """Wait for one child. A death, or a missing result, is a doubt."""
    _, status = os.waitpid(pid, 0)
    code = os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else (status >> 8)
    if code != 0:
        raise RuntimeError("%s pid %d exited %d" % (label, pid, code))


def _contiguous_chunks(paths, jobs):
    n = len(paths)
    if jobs < 1:
        jobs = 1
    if jobs > n:
        jobs = n
    base, extra = divmod(n, jobs)
    chunks = []
    start = 0
    for i in range(jobs):
        size = base + (1 if i < extra else 0)
        if size == 0:
            continue
        chunks.append(paths[start:start + size])
        start += size
    return chunks


def _write_fused_out(obj):
    fd_str = _raw_env("PTC_FUSED_OUT_FD", "")
    if not fd_str:
        raise RuntimeError("PTC_FUSED_OUT_FD is empty")
    fd = int(fd_str)
    data = json.dumps(obj).encode("utf-8")
    try:
        view = memoryview(data)
        while view:
            n = os.write(fd, view)
            view = view[n:]
    finally:
        try:
            os.close(fd)
        except OSError:
            pass


def _read_fused_in():
    fd_str = _raw_env("PTC_FUSED_IN_FD", "")
    if not fd_str:
        raise RuntimeError("PTC_FUSED_IN_FD is empty")
    fd = int(fd_str)
    chunks = []
    try:
        while True:
            buf = os.read(fd, 65536)
            if not buf:
                break
            chunks.append(buf)
    finally:
        try:
            os.close(fd)
        except OSError:
            pass
    return json.loads(b"".join(chunks).decode("utf-8"))


@pytest.hookimpl(tryfirst=True)
def pytest_collection(session):
    if _discover_mode() == "walk":
        role = _discover_role()
        if role == "":
            # The parent has loaded pytest, plugins and conftests. It does
            # not collect. The walk child and the chunk children do.
            try:
                return _discover_parent_fork(session)
            except Exception as exc:
                try:
                    _write_discover_result({
                        "ok": False,
                        "error": "discover raised: %s: %s" % (type(exc).__name__, exc),
                        "files": [],
                    })
                except Exception:
                    pass
                os._exit(0)
        # Walk child and chunk child: pytest collects. The walk child has
        # the module-suppressing hook; the chunk child does not.
        return None
    if _MODE == "fused" and _discover_role() == "walk":
        return None
    if _raw_env("PTC_REPORT_ONLY") == "1" and not _IS_CHILD[0] and _MODE != "fused":
        session.config.pluginmanager.unregister(name="terminalreporter")
        _feed_cached_reports(session)
        session.items = []
        session.testsfailed = 0
        return True
    if _MODE not in ("zygote", "fused") or _IS_CHILD[0] or _SHARED_FALLBACK[0]:
        return None
    if not _RECORD_DIR or (_MODE == "zygote" and not _FILES_FILE):
        return None

    # active_count is the fallback predicate it has always been: a thread that
    # has exited but is not yet joined still counts. Names are only the reason.
    if _PROBE_MODE:
        _flush_probes("<session>")
    threads = threading.active_count()
    thread_names = _non_main_thread_names() if threads > 1 else []
    new_socks = _new_connected_sockets()
    open_socks = len(new_socks)
    sess_ctx = _CTX.get("<session>") or {}
    sess_reads = set(sess_ctx.get("reads", set())) - set(sess_ctx.get("outputs", set()))
    fell_back = threads > 1 or open_socks > 0
    fallback_reason = _zygote_fallback_reason(thread_names, new_socks) if fell_back else ""

    if _MODE == "fused":
        walk_rec = getattr(session.config, "_ptc_discover_paths", None)
        if not isinstance(walk_rec, dict) or not walk_rec.get("ok"):
            err = walk_rec.get("error") if isinstance(walk_rec, dict) else "walk wrote no paths"
            try:
                _write_fused_out({"ok": False, "error": err or "walk failed"})
            except Exception:
                pass
            os._exit(0)
        if fell_back:
            try:
                _write_fused_out({"ok": False, "error": "fork unsafe: " + fallback_reason})
            except Exception:
                pass
            os._exit(0)
        raw_paths = [p for p in (walk_rec.get("paths") or []) if isinstance(p, str) and p]
        try:
            _write_fused_out({"ok": True, "paths": raw_paths})
        except Exception:
            os._exit(1)
        sys.stdout.flush()
        sys.stderr.flush()
        gc.collect()
        gc.freeze()
        try:
            reply = _read_fused_in()
        except Exception:
            os._exit(1)
        action = reply.get("action", "exit") if isinstance(reply, dict) else "exit"
        if action == "exit":
            exit_code = int(reply.get("code", 0)) if isinstance(reply, dict) else 0
            if exit_code != 0:
                os._exit(exit_code)
            _FUSED_EXIT_CODE[0] = 0
            session.config.pluginmanager.unregister(name="terminalreporter")
            session.items = []
            session.testsfailed = 0
            return True
        if reply.get("cachedReportsFile"):
            _CACHED_REPORTS_FILE_OVERRIDE[0] = str(reply["cachedReportsFile"])
        if action == "report_only":
            _FUSED_REPORT_ONLY[0] = True
            session.config.pluginmanager.unregister(name="terminalreporter")
            _feed_cached_reports(session)
            session.items = []
            session.testsfailed = 0
            return True
        files = [str(x) for x in (reply.get("files") or []) if x]
    else:
        with open(_FILES_FILE, "r", encoding="utf-8") as fh:
            files = [line.strip() for line in fh if line.strip()]

    zygote_rec = {
        "modules": _repo_modules_from_sys(),
        "reads": sorted(_rel_repo(p) for p in sess_reads if _is_repo_path(p)),
        "envReads": sorted(sess_ctx.get("env_reads", set())),
        "executedFuncs": _executed_funcs_of(sess_ctx),
        "threads": threads,
        "openSockets": open_socks,
        "fellBack": fell_back,
        "fallbackReason": fallback_reason,
    }
    if _PROBE_MODE:
        zygote_rec["probeMode"] = True
        zygote_rec["instrumentedFiles"] = sorted(_INSTRUMENTED_FILES)
    _write_json(os.path.join(_RECORD_DIR, "zygote.json"), zygote_rec)

    if fell_back:
        # Never silent: an agent harness used to hide this behind a 2x slowdown.
        sys.stderr.write("ptc: zygote fallback: %s\n" % fallback_reason)
        sys.stderr.flush()
        _SHARED_FALLBACK[0] = True
        session.config.args = files
        return None

    if _MODE != "fused":
        sys.stdout.flush()
        sys.stderr.flush()
        gc.collect()
        gc.freeze()

    _tr_parent = session.config.pluginmanager.getplugin("terminalreporter")

    jobs = max(1, min(_JOBS, len(files))) if files else 1
    free_slots = list(range(jobs))
    queue = list(files)
    running = {}
    exitfirst = bool(getattr(session.config.option, "exitfirst", False))

    collected_count = 0
    seen_nodeids = set()
    failed_count = 0
    any_failed = False
    any_collection_error = False
    completed_by_file = {}

    def reap_one():
        nonlocal failed_count, any_failed, any_collection_error
        pid, status = os.wait()
        f, slot, out_path, rep_path, child_tmproot = running.pop(pid)
        free_slots.append(slot)
        if child_tmproot:
            shutil.rmtree(child_tmproot, ignore_errors=True)
        exit_code = os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else (status >> 8)
        child_collect_error = False
        if exit_code not in (0, 1, 5):
            child_collect_error = True
            any_collection_error = True
        raw_out = ""
        if os.path.exists(out_path):
            try:
                with open(out_path, "r", encoding="utf-8", errors="replace") as ofh:
                    raw_out = ofh.read()
            finally:
                try:
                    os.remove(out_path)
                except OSError:
                    pass
        collect_skipped_in_child = False
        items = []
        if os.path.exists(rep_path):
            try:
                with open(rep_path, "r", encoding="utf-8") as rfh:
                    for line in rfh:
                        line = line.strip()
                        if not line:
                            continue
                        item = json.loads(line)
                        items.append(item)
                        kind = item.get("kind")
                        data = item.get("data") or {}
                        if kind == "collect":
                            outc = data.get("outcome")
                            if outc == "failed":
                                child_collect_error = True
                                any_collection_error = True
                                any_failed = True
                            elif outc == "skipped":
                                collect_skipped_in_child = True
                        elif kind == "log":
                            nid = data.get("nodeid")
                            if nid:
                                seen_nodeids.add(nid)
                            if data.get("outcome") == "failed":
                                failed_count += 1
                                any_failed = True
            finally:
                try:
                    os.remove(rep_path)
                except OSError:
                    pass

        if exit_code != 0:
            if _MODE == "fused":
                if not (exit_code == 5 and not child_collect_error):
                    any_failed = True
            elif not (exit_code == 5 and collect_skipped_in_child and not any_collection_error):
                any_failed = True

        if not items:
            any_failed = True
            any_collection_error = True
            abs_f = os.path.realpath(f)
            rel_f = _rel_repo(abs_f)
            if exit_code < 0:
                reason = "signal %d" % (-exit_code)
            else:
                reason = "exit status %d" % exit_code
            msg = "ptc: child process for %s exited with %s without writing reports" % (rel_f, reason)
            items.append({
                "kind": "synthetic_collect_error",
                "data": {"nodeid": rel_f, "msg": msg},
            })
            if _RECORD_DIR:
                _write_json(os.path.join(_RECORD_DIR, "%s-crash-%d.json" % (_slug(abs_f), pid)), {
                    "file": rel_f,
                    "absFile": abs_f,
                    "tests": {},
                    "expectedNodeids": [],
                    "errors": ["crash:" + rel_f],
                    "crashed": True,
                    "durationMs": 0,
                    "output": raw_out,
                    "collectionImports": [],
                    "executedFuncs": [],
                    "reads": [],
                    "outputs": [],
                    "closedPorts": [],
                    "unresolvedHosts": [],
                    "envReads": [],
                    "uncacheableReasons": ["child exited without reports (%s)" % reason],
                    "uncacheableEvidence": [{"reason": "child exited without reports (%s)" % reason, "detail": reason}],
                    "staticOnly": _STATIC_ONLY,
                    "sharedProcess": False,
                })

        has_selected_or_err = (
            child_collect_error
            or collect_skipped_in_child
            or not items
            or any(item.get("kind") in ("log", "synthetic_collect_error") for item in items)
        )
        warning_items = [item for item in items if item.get("kind") == "warning"]
        completed_by_file[f] = (
            raw_out if has_selected_or_err else "",
            items if has_selected_or_err else warning_items,
        )

    while (queue and not (exitfirst and any_failed)) or running:
        while queue and free_slots and not (exitfirst and any_failed):
            f = queue.pop(0)
            slot = free_slots.pop(0)
            slug = _slug(f)
            out_path = os.path.join(_RECORD_DIR, slug + ".out")
            rep_path = os.path.join(_RECORD_DIR, slug + ".reports.jsonl")
            child_tmproot = ""
            tf = getattr(session.config, "_tmp_path_factory", None)
            if tf is None or getattr(tf, "_given_basetemp", None) is None:
                try:
                    child_tmproot = tempfile.mkdtemp(prefix="ptc-child-tmp-")
                except OSError:
                    child_tmproot = ""
            t0 = time.perf_counter()
            sys.stdout.flush()
            sys.stderr.flush()
            _INTERNAL_FORK[0] = True
            pid = os.fork()
            _INTERNAL_FORK[0] = False
            if pid == 0:
                _IS_CHILD[0] = True
                # register_at_fork also restarts monitoring. Call it here too
                # so a child is recorded even if that hook did not run.
                if _PROBE_MODE:
                    _zero_probes()
                _restart_monitoring()
                _CHILD_FILE[0] = os.path.realpath(f)
                _CHILD_T0[0] = t0
                _sync_subproc_file_env(_CHILD_FILE[0])
                wid = "gw%d" % slot
                os.environ["PYTEST_XDIST_WORKER"] = wid
                if child_tmproot:
                    os.environ["PYTEST_DEBUG_TEMPROOT"] = child_tmproot
                    _IGNORED_PREFIXES.append(os.path.realpath(child_tmproot))
                    _sync_subproc_ignored_prefixes()
                    if tf is not None:
                        try:
                            tf._basetemp = None
                            tf._exit_stack = contextlib.ExitStack()
                        except Exception:
                            pass
                session.config.workerinput = {"workerid": wid, "workercount": jobs}
                session.config._ptc_rep_path = rep_path
                session.config._ptc_out_path = out_path
                session.config._ptc_exit = 0
                session.testsfailed = 0
                session.testscollected = 0
                session.shouldstop = False
                session.shouldfail = False
                session.items = []
                fd = os.open(out_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
                os.dup2(fd, 1)
                os.dup2(fd, 2)
                if fd > 2:
                    os.close(fd)
                tr = session.config.pluginmanager.getplugin("terminalreporter")
                if tr is not None:
                    tw = getattr(tr, "_tw", None)
                    if tw is not None and hasattr(tw, "_file"):
                        try:
                            tw._file = open(os.devnull, "w", encoding="utf-8")
                        except OSError:
                            pass
                session.config.args = [f]
                return None
            running[pid] = (f, slot, out_path, rep_path, child_tmproot)
        if running:
            reap_one()

    # Replay child reports only after all children have finished so parent session
    # counters and plugins are never mutated before a child is forked.
    # Replay in files order so cold-run summary output is deterministic.
    for f in files:
        if f not in completed_by_file:
            continue
        raw_out, items = completed_by_file[f]
        if raw_out:
            sys.stdout.write(raw_out)
            sys.stdout.flush()
        for item in items:
            kind = item["kind"]
            if kind == "synthetic_collect_error":
                rep = _make_collect_error_report(item["data"]["nodeid"], item["data"]["msg"])
                if rep is not None:
                    session.config.hook.pytest_collectreport(report=rep)
                else:
                    sys.stderr.write(item["data"]["msg"] + "\n")
                    sys.stderr.flush()
                continue
            if kind == "logstart":
                session.config.hook.pytest_runtest_logstart(
                    nodeid=item["data"]["nodeid"],
                    location=_normalize_three_tuple(item["data"]["location"]),
                )
                continue
            if kind == "logfinish":
                session.config.hook.pytest_runtest_logfinish(
                    nodeid=item["data"]["nodeid"],
                    location=_normalize_three_tuple(item["data"]["location"]),
                )
                continue
            if kind == "warning":
                wdata = item["data"]
                if isinstance(wdata, dict) and wdata.get("childConfig"):
                    _PENDING_CHILD_CONFIG_WARNINGS.append(wdata)
                else:
                    wr = _make_warning_report(wdata)
                    if wr is not None and _tr_parent is not None:
                        _add_warning_to_tr(_tr_parent, wr)
                continue
            data = _normalize_report_data(item["data"])
            rep = session.config.hook.pytest_report_from_serializable(
                config=session.config, data=data
            )
            rep = _normalize_report(rep)
            if kind == "collect":
                session.config.hook.pytest_collectreport(report=rep)
                if getattr(rep, "failed", False):
                    any_collection_error = True
                elif getattr(rep, "result", None):
                    for r in rep.result:
                        if getattr(r, "nodeid", None) and not hasattr(r, "collect"):
                            collected_count += 1
            elif kind == "log":
                session.config.hook.pytest_runtest_logreport(report=rep)

    fed_count = _feed_cached_reports(session)
    collected_count = max(collected_count, len(seen_nodeids))
    if collected_count == 0 and fed_count > 0 and not any_collection_error and not any_failed:
        collected_count = fed_count
    session.testscollected = collected_count
    if any_collection_error and failed_count == 0:
        session.testsfailed = 1
    elif any_failed and failed_count == 0:
        session.testsfailed = 1
    else:
        session.testsfailed = failed_count
    session.items = []
    session.config._ptc_parent_collection_err = any_collection_error
    _IN_PARENT_POSTFORK[0] = True
    return True


def _to_int_or_none(val):
    if val is None:
        return None
    if isinstance(val, int) and not isinstance(val, bool):
        return val
    try:
        return int(val)
    except (TypeError, ValueError):
        return val


def _normalize_three_tuple(val):
    if isinstance(val, list):
        if len(val) == 3:
            return (str(val[0]), _to_int_or_none(val[1]), str(val[2]))
        return tuple(val)
    if isinstance(val, tuple) and len(val) == 3:
        lineno = _to_int_or_none(val[1])
        if not isinstance(val[0], str) or not isinstance(val[2], str) or lineno is not val[1]:
            return (str(val[0]), lineno, str(val[2]))
    return val


def _normalize_pair_list(items):
    if not isinstance(items, list):
        return items
    return [tuple(x) if isinstance(x, list) else x for x in items]


def _normalize_report_data(data):
    if not isinstance(data, dict):
        return data
    if "longrepr" in data:
        data["longrepr"] = _normalize_three_tuple(data["longrepr"])
    if "location" in data:
        data["location"] = _normalize_three_tuple(data["location"])
    if "sections" in data:
        data["sections"] = _normalize_pair_list(data["sections"])
    if "user_properties" in data:
        data["user_properties"] = _normalize_pair_list(data["user_properties"])
    return data


def _normalize_report(rep):
    if rep is None:
        return rep
    lr = getattr(rep, "longrepr", None)
    norm_lr = _normalize_three_tuple(lr)
    if norm_lr is not lr:
        rep.longrepr = norm_lr
    if not isinstance(getattr(type(rep), "location", None), property):
        loc = getattr(rep, "location", None)
        norm_loc = _normalize_three_tuple(loc)
        if norm_loc is not loc:
            rep.location = norm_loc
    secs = getattr(rep, "sections", None)
    if isinstance(secs, list):
        rep.sections = _normalize_pair_list(secs)
    props = getattr(rep, "user_properties", None)
    if isinstance(props, list):
        rep.user_properties = _normalize_pair_list(props)
    return rep


def _make_cached_test_report(nodeid, outcome, reason="", skip_path="", lineno=None, when=None):
    fspath, _, domain = nodeid.partition("::")
    fspath_str = str(fspath)
    location = (fspath_str, None, str(domain.replace("::", ".")))
    line_num = _to_int_or_none(lineno)
    if not isinstance(line_num, int) or isinstance(line_num, bool) or line_num <= 0:
        line_num = 1
    skip_fspath = str(skip_path) if skip_path else fspath_str
    reason_str = str(reason) if reason else ""
    phase = when or ("setup" if outcome == "skipped" else "call")
    if outcome == "skipped":
        return pytest.TestReport(
            nodeid=nodeid,
            location=location,
            keywords={},
            outcome="skipped",
            longrepr=(skip_fspath, line_num, reason_str or "Skipped"),
            when=phase,
        )
    if outcome == "xfailed":
        rep = pytest.TestReport(
            nodeid=nodeid,
            location=location,
            keywords={},
            outcome="skipped",
            longrepr=(skip_fspath, line_num, reason_str),
            when=phase,
        )
        rep.wasxfail = reason_str
        return rep
    if outcome == "xpassed":
        rep = pytest.TestReport(
            nodeid=nodeid,
            location=location,
            keywords={},
            outcome="passed",
            longrepr=None,
            when=phase,
        )
        rep.wasxfail = reason_str
        return rep
    return pytest.TestReport(
        nodeid=nodeid,
        location=location,
        keywords={},
        outcome="passed",
        longrepr=None,
        when=phase,
    )


def _junit_logxml(config):
    """The LogXML instance pytest registered for --junit-xml, if any.

    pytest registers that instance unnamed:
    config.stash[xml_key] = LogXML(...); pluginmanager.register(that).
    pluginmanager.get_plugin("junitxml") is the module, which has no
    pytest_runtest_logreport. config._store is a Stash and is not iterable.
    """
    try:
        import _pytest.junitxml as junitxml
    except ImportError:
        junitxml = None
    if junitxml is not None:
        key = getattr(junitxml, "xml_key", None)
        stash = getattr(config, "stash", None)
        get = getattr(stash, "get", None)
        if key is not None and callable(get):
            try:
                xml = get(key, None)
            except Exception:
                xml = None
            if type(xml).__name__ == "LogXML" and hasattr(xml, "pytest_runtest_logreport"):
                return xml
    pm = getattr(config, "pluginmanager", None)
    get_plugins = getattr(pm, "get_plugins", None)
    if not callable(get_plugins):
        return None
    try:
        plugins = get_plugins()
    except Exception:
        return None
    for plugin in plugins:
        if type(plugin).__module__ == "_pytest.junitxml" and type(plugin).__name__ == "LogXML":
            return plugin
    return None


def _make_cached_collect_skip_report(nodeid, reason="", skip_path="", lineno=None):
    fspath_str = str(nodeid)
    line_num = _to_int_or_none(lineno)
    if not isinstance(line_num, int) or isinstance(line_num, bool) or line_num <= 0:
        line_num = 1
    skip_fspath = str(skip_path) if skip_path else fspath_str
    reason_str = str(reason) if reason else "Skipped"
    try:
        from _pytest.reports import CollectReport
    except ImportError:
        CollectReport = getattr(pytest, "CollectReport", None)
    if CollectReport is not None:
        return CollectReport(
            nodeid=nodeid,
            outcome="skipped",
            longrepr=(skip_fspath, line_num, reason_str),
            result=[],
        )
    return _make_cached_test_report(nodeid, "skipped", reason_str, skip_path=skip_path, lineno=lineno)


def _feed_one_cached_report(session, xml, nodeid, outcome, reason, skip_path, lineno, duration):
    """Hand one cached test to the junitxml plugin.

    setup, call and teardown, in that order, is what a real run produces and
    what LogXML appends from. A skip is reported at setup, matching
    pytest.skip. Module-level collection skips (no "::" in nodeid) are passed
    as CollectReport to xml.pytest_collectreport. The stored duration goes on
    the phase that carries the outcome. The hook is not called:
    terminalreporter already has the report for its own summary, and calling the
    hook would record the testcase twice.
    """
    if xml is None:
        return
    if "::" not in nodeid and outcome == "skipped" and hasattr(xml, "pytest_collectreport"):
        rep = _make_cached_collect_skip_report(nodeid, reason, skip_path=skip_path, lineno=lineno)
        xml.pytest_collectreport(rep)
        return
    phases = ("setup", "call", "teardown")
    outcome_phase = "call"
    if outcome == "skipped":
        outcome_phase = "setup"
    for phase in phases:
        if phase == outcome_phase:
            rep = _make_cached_test_report(
                nodeid, outcome, reason, skip_path=skip_path, lineno=lineno, when=phase,
            )
        else:
            rep = _make_cached_test_report(nodeid, "passed", "", when=phase)
        if duration and phase == outcome_phase:
            rep.duration = duration
        xml.pytest_runtest_logreport(rep)


def _junitxml_requested():
    """True when this pytest was started with --junit-xml / --junitxml.

    PTC_JUNIT_XML is set by ptc. The flag is also checked on the command
    line so a direct plugin load (the lookup test) is covered.
    """
    if _raw_env("PTC_JUNIT_XML"):
        return True
    for arg in sys.argv:
        if arg == "--junit-xml" or arg == "--junitxml" or arg.startswith("--junit-xml=") or arg.startswith("--junitxml="):
            return True
    return False


def _feed_cached_reports(session):
    if _CACHED_FED[0] or _IS_CHILD[0]:
        return 0
    path = _CACHED_REPORTS_FILE_OVERRIDE[0] or _raw_env("PTC_CACHED_REPORTS_FILE", "")
    if not path or not os.path.exists(path):
        return 0
    _CACHED_FED[0] = True
    tr = session.config.pluginmanager.getplugin("terminalreporter")
    xml = _junit_logxml(session.config)
    if xml is None and _junitxml_requested():
        # An incomplete XML is worse than no cache. The parent sees this line
        # and reruns the selection with plain pytest.
        sys.stderr.write("ptc: warning: --junit-xml set but the junitxml plugin instance was not found; falling back to pytest\n")
        sys.stderr.flush()
        return 0
    try:
        with open(path, "r", encoding="utf-8") as fh:
            entries = json.load(fh)
    except Exception:
        return 0
    if not isinstance(entries, list):
        return 0
    count = 0
    try:
        for entry in entries:
            if not isinstance(entry, dict):
                continue
            tests = [t for t in (entry.get("tests") or []) if isinstance(t, dict) and t.get("nodeid")]
            file_dur = entry.get("durationMs") or 0
            per_test = (float(file_dur) / 1000.0 / len(tests)) if tests and file_dur else 0.0
            for t in tests:
                nodeid = t.get("nodeid") or ""
                outcome = t.get("outcome") or "passed"
                reason = t.get("reason") or ""
                skip_path = t.get("skipPath") or ""
                lineno = t.get("lineno")
                if "::" not in nodeid and outcome == "skipped":
                    call = _make_cached_collect_skip_report(
                        nodeid, reason, skip_path=skip_path, lineno=lineno,
                    )
                else:
                    call = _make_cached_test_report(
                        nodeid, outcome, reason, skip_path=skip_path, lineno=lineno,
                    )
                if tr is not None:
                    res = session.config.hook.pytest_report_teststatus(report=call, config=session.config)
                    cat = res[0] if res else ""
                    if cat:
                        tr.stats.setdefault(cat, []).append(call)
                _feed_one_cached_report(
                    session, xml, nodeid, outcome, reason, skip_path, lineno, per_test,
                )
                count += 1
            if tr is not None:
                for w in (entry.get("warnings") or []):
                    wr = _make_warning_report(w)
                    if wr is not None:
                        _add_warning_to_tr(tr, wr)
    except Exception as exc:
        sys.stderr.write("ptc: warning: failed to feed cached reports: %s\n" % exc)
        sys.stderr.flush()
    return count


@pytest.hookimpl(hookwrapper=True, tryfirst=True)
def pytest_terminal_summary(terminalreporter, exitstatus, config):
    if _IS_CHILD[0]:
        yield
        return
    _flush_pending_child_config_warnings(config)
    outcome = yield
    if outcome.excinfo is not None:
        exc_type, exc_val, _ = outcome.excinfo
        sys.stderr.write("ptc: warning: terminal summary failed: %s: %s\n" % (exc_type.__name__, exc_val))
        sys.stderr.flush()
        outcome.force_result(None)


@pytest.hookimpl(tryfirst=True)
def pytest_runtestloop(session):
    if _FUSED_EXIT_CODE[0] is not None or (_MODE in ("zygote", "fused") and not _IS_CHILD[0] and not _SHARED_FALLBACK[0]):
        return True
    return None


@pytest.hookimpl(tryfirst=True)
def pytest_report_header(config):
    # A full hit starts pytest only to write --junit-xml. The session header
    # would be a second "test session starts" next to the replay ptc prints.
    if _raw_env("PTC_REPORT_ONLY") == "1":
        return ""
    return None


@pytest.hookimpl(trylast=True)
def pytest_sessionfinish(session, exitstatus):
    if _discover_mode() == "walk" and _discover_role() == "chunk":
        # _discover_chunk_finish os._exit(0)s after writing the result.
        # Reaching the exit below means it raised or returned, which is a
        # doubt: the parent falls back to the serial collect.
        try:
            _discover_chunk_finish(session)
        except Exception as exc:
            try:
                _write_discover_result({
                    "ok": False,
                    "error": "chunk raised: %s: %s" % (type(exc).__name__, exc),
                    "files": [],
                })
            except Exception:
                pass
        os._exit(1)
    if _IS_CHILD[0]:
        session.config._ptc_exit = int(exitstatus)
        _child_items = _CHILD_WARNINGS[:]
        _CHILD_WRITTEN_WARN_COUNT[0] = len(_child_items)
        _child_wdicts = [_finalize_shared_warning(w, session.config) for w in _child_items]
        if _CHILD_FILE[0] and _child_wdicts:
            _FILE_WARNINGS[_CHILD_FILE[0]] = _child_wdicts
        for _wd in _child_wdicts:
            _CHILD_REPORTS.append(("warning", _wd))
        rep_path = getattr(session.config, "_ptc_rep_path", "")
        if rep_path:
            with open(rep_path, "w", encoding="utf-8") as fh:
                for kind, rep in _CHILD_REPORTS:
                    if kind in ("logstart", "logfinish", "warning"):
                        fh.write(json.dumps({"kind": kind, "data": rep}) + "\n")
                        continue
                    data = session.config.hook.pytest_report_to_serializable(
                        config=session.config, report=rep
                    )
                    fh.write(json.dumps({"kind": kind, "data": data}) + "\n")
        out_path = getattr(session.config, "_ptc_out_path", "")
        raw_stdout = ""
        sys.stdout.flush()
        sys.stderr.flush()
        if out_path and os.path.exists(out_path):
            try:
                with open(out_path, "r", encoding="utf-8", errors="replace") as ofh:
                    raw_stdout = ofh.read()
            except OSError:
                pass
        _CHILD_RAW_STDOUT[0] = raw_stdout
        f = _CHILD_FILE[0]
        if f and _RECORD_DIR:
            rec = _build_file_record(f, raw_stdout=raw_stdout, shared=False)
            _write_json(os.path.join(_RECORD_DIR, "%s-%d.json" % (_slug(f), os.getpid())), rec)
        return

    if _FUSED_EXIT_CODE[0] is not None:
        session.testsfailed = 0
        session.exitstatus = _FUSED_EXIT_CODE[0]
        session.config._ptc_parent_summary_phase = True
        return

    if _raw_env("PTC_REPORT_ONLY") == "1" or _FUSED_REPORT_ONLY[0]:
        # Nothing ran. The cached reports are the result, and a hit is a pass.
        # junitxml writes from the reports it was fed in this hook.
        _feed_cached_reports(session)
        session.testsfailed = 0
        session.exitstatus = 0
        session.config._ptc_parent_summary_phase = True
        return

    if _MODE in ("zygote", "fused") and not _SHARED_FALLBACK[0]:
        if getattr(session.config, "_ptc_parent_collection_err", False):
            session.exitstatus = 2
        elif session.testsfailed > 0:
            session.exitstatus = 1
        elif session.testscollected == 0:
            session.exitstatus = 5
        else:
            session.exitstatus = 0
        session.config._ptc_parent_summary_phase = True
        return

    # Shared-process mode (or zygote fallback): write one record per file in this process,
    # plus a session record for pre-test reads/envReads.
    _feed_cached_reports(session)
    if _RECORD_DIR:
        if _MON is not None:
            try:
                _MON.set_events(_MON_TOOL, 0)
            except Exception:
                pass
        files = set(_EXPECTED_BY_FILE.keys()) | set(_FILE_TESTS.keys()) | set(_FILE_ERRORS.keys())
        for f in sorted(files):
            rec = _build_file_record(f, raw_stdout="", shared=True)
            _write_json(os.path.join(_RECORD_DIR, "%s-%d.json" % (_slug(f), os.getpid())), rec)
        if _PROBE_MODE:
            _flush_probes("<session>")
        sess_ctx = _CTX.get("<session>") or {}
        sess_reads = set(sess_ctx.get("reads", set())) - set(sess_ctx.get("outputs", set()))
        sess_imports = set(sess_ctx.get("collection_imports", set()))
        sess_funcs = sess_ctx.get("executed_funcs") or set()
        if sess_reads or sess_imports or sess_ctx.get("env_reads") or sess_funcs or _PROBE_MODE:
            sess_rec = {
                "session": True,
                "modules": sorted(_rel_repo(p) for p in sess_imports if _is_repo_path(p)),
                "reads": sorted(_rel_repo(p) for p in sess_reads if _is_repo_path(p)),
                "envReads": sorted(sess_ctx.get("env_reads", set())),
                "executedFuncs": _executed_funcs_of(sess_ctx),
            }
            if _PROBE_MODE:
                sess_rec["probeMode"] = True
                sess_rec["instrumentedFiles"] = sorted(_INSTRUMENTED_FILES)
            _write_json(os.path.join(_RECORD_DIR, "session-%d.json" % os.getpid()), sess_rec)
    session.config._ptc_parent_summary_phase = True


@pytest.hookimpl(trylast=True)
def pytest_unconfigure(config):
    if _IS_CHILD[0]:
        if len(_CHILD_WARNINGS) > _CHILD_WRITTEN_WARN_COUNT[0]:
            _flush_child_extra_warnings(type("_S", (), {"config": config})())
        sys.stdout.flush()
        sys.stderr.flush()
        os._exit(int(getattr(config, "_ptc_exit", 0)))
    if _RECORD_DIR and _discover_role() == "" and not _raw_env("PYTEST_XDIST_WORKER"):
        sess_warns = [_finalize_shared_warning(w, config) for w in _SHARED_SESSION_WARNINGS]
        cfg_warns = [_finalize_shared_warning(w, config) for w in _PARENT_POSTFORK_CONFIG_WARNINGS]
        tr = config.pluginmanager.getplugin("terminalreporter")
        total_warnings = len(tr.stats.get("warnings", [])) if tr is not None else len(sess_warns)
        _write_json(os.path.join(_RECORD_DIR, "warnings-%d.json" % os.getpid()), {
            "totalWarnings": total_warnings,
            "sessionWarnings": sess_warns,
            "parentPostforkConfigWarnings": cfg_warns,
        })
