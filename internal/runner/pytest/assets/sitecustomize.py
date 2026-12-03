"""pytestcache (ptc) subprocess tracer — stdlib only, Python 3.9+.

Loaded via PYTHONPATH bootstrap dir before any existing sitecustomize.
Chains to any downstream sitecustomize on sys.path.
"""
import atexit
import errno
import importlib.machinery
import importlib.util
import ipaddress
import json
import os
import shutil
import socket
import sys
import tempfile
import threading
import time
import uuid
import weakref


def _ptc_chain_sitecustomize():
    self_dir = os.path.realpath(os.path.dirname(__file__))
    search = []
    for entry in sys.path:
        try:
            target = entry if entry else "."
            if os.path.realpath(target) == self_dir:
                continue
        except OSError:
            continue
        search.append(entry)
    spec = importlib.machinery.PathFinder.find_spec("sitecustomize", search)
    if spec is None or spec.loader is None:
        return
    mod = importlib.util.module_from_spec(spec)
    sys.modules["sitecustomize"] = mod
    spec.loader.exec_module(mod)


def _ptc_install_subproc_tracer():
    if os.environ.get("PTC_SUBPROC_ACTIVE") != "1":
        return
    subproc_dir = os.environ.get("PTC_SUBPROC_DIR", "")
    subproc_file = os.environ.get("PTC_SUBPROC_FILE", "")
    subproc_slug = os.environ.get("PTC_SUBPROC_SLUG", "")
    subproc_nodeid = os.environ.get("PTC_SUBPROC_NODEID", "")
    if not subproc_dir or not subproc_file or not subproc_slug:
        return

    try:
        import _socket as _raw_socket
    except ImportError:
        _raw_socket = socket

    repo_root = os.path.realpath(os.environ.get("PTC_REPO_ROOT", os.getcwd()))
    runtime_dir = os.path.realpath(os.environ.get("PTC_RUNTIME_DIR", "")) if os.environ.get("PTC_RUNTIME_DIR") else ""
    record_dir = os.path.realpath(os.environ.get("PTC_RECORD_DIR", "")) if os.environ.get("PTC_RECORD_DIR") else ""
    ignored_env = os.environ.get("PTC_SUBPROC_IGNORED_PREFIXES", "")
    ignored_prefixes = []
    for p in [tempfile.gettempdir(), runtime_dir, record_dir, subproc_dir] + (ignored_env.split(os.pathsep) if ignored_env else []):
        if p:
            ignored_prefixes.append(os.path.realpath(p))
    ignored_segments = ("/__pycache__/", "/.pytest_cache/", "/.git/", "/.venv/", "/venv/", "/site-packages/")
    ignored_env_keys = frozenset({
        "PYTEST_CURRENT_TEST",
        "PYTEST_XDIST_WORKER",
        "PYTEST_DEBUG_TEMPROOT",
        "PYTHONPATH",
    })

    py_reals = set()
    raw_reals = os.environ.get("PTC_SUBPROC_PY_REALS", "")
    for p in raw_reals.split(os.pathsep):
        if p:
            py_reals.add(os.path.realpath(p))
    if sys.executable:
        py_reals.add(os.path.realpath(sys.executable))

    token = "%d.%d.%s" % (os.getpid(), time.time_ns(), uuid.uuid4().hex[:8])
    start_path = os.path.join(subproc_dir, "%s.%s.start" % (subproc_slug, token))
    done_path = os.path.join(subproc_dir, "%s.%s.done.json" % (subproc_slug, token))
    try:
        os.makedirs(subproc_dir, exist_ok=True)
        with open(start_path, "w", encoding="utf-8") as fh:
            fh.write("1")
    except OSError:
        return

    lock = threading.Lock()
    in_hook = threading.local()
    probing = threading.local()
    done_flag = [False]
    max_evidence = 10
    max_subproc_args = 5
    max_str_len = 200
    state = {
        "reads": set(),
        "outputs": set(),
        "env_reads": set(),
        "uncacheable": set(),
        "loopback": set(),
        "loopback_events": [],
        "loopback_ev_seen": set(),
        "closed_ports": set(),
        "unresolved": set(),
        "python_spawns": 0,
        "python_spawn_ev": [],
        "bound_ports": set(),
        "bound_unix": set(),
        "pending_binds": [],
        "evidence": [],
        "evidence_seen": set(),
    }

    orig_getitem = os._Environ.__getitem__
    orig_contains = os._Environ.__contains__
    orig_iter = os._Environ.__iter__
    orig_getaddrinfo = socket.getaddrinfo
    env_names_key = "ptc:env-names"
    resolve_lock = threading.Lock()
    resolve_observed = {}
    resolve_in_wrapper = threading.local()

    af_unix = getattr(socket, "AF_UNIX", None)
    eai_noname = getattr(socket, "EAI_NONAME", None)
    eai_nodata = getattr(socket, "EAI_NODATA", None)
    name_res_events = frozenset({"socket.getaddrinfo", "socket.gethostbyname", "socket.gethostbyaddr"})
    sock_addr_events = frozenset({"socket.bind", "socket.sendto", "socket.sendmsg"})

    def is_under(path, prefix):
        return path == prefix or path.startswith(prefix + os.sep)

    def is_ignored_path(abs_path):
        for pref in ignored_prefixes:
            if pref and not is_under(repo_root, pref) and is_under(abs_path, pref):
                return True
        slash = "/" + abs_path.replace(os.sep, "/") + "/"
        for seg in ignored_segments:
            if seg in slash:
                return True
        if abs_path.endswith((".pyc", ".pyo")):
            return True
        return False

    def is_repo_path(abs_path):
        return is_under(abs_path, repo_root) and not is_ignored_path(abs_path)

    def rel_repo(abs_path):
        return os.path.relpath(abs_path, repo_root).replace(os.sep, "/")

    def to_path_str(val):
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

    def is_write_open(mode, flags):
        if isinstance(mode, str) and any(c in mode for c in ("w", "a", "x", "+")):
            return True
        if isinstance(flags, int):
            write_mask = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_TRUNC | os.O_APPEND
            if flags & write_mask:
                return True
        return False

    def is_stdlib_loader_caller():
        try:
            frame = sys._getframe(2)
        except (ValueError, AttributeError):
            return False
        while frame is not None:
            fn = frame.f_code.co_filename.replace("\\", "/")
            if "importlib" in fn:
                return True
            if fn and not fn.startswith("<") and is_repo_path(os.path.realpath(fn)):
                return False
            frame = frame.f_back
        return False

    def is_session_python(executable, env_arg=None):
        exe = to_path_str(executable)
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
        return resolved in py_reals

    unspecified_connect_platform_ok = (sys.platform == "darwin" or sys.platform.startswith("linux"))
    sock_type_mask = ~(getattr(socket, "SOCK_NONBLOCK", 0) | getattr(socket, "SOCK_CLOEXEC", 0))

    def normalize_host_str(host):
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

    def is_loopback_host(host):
        h = normalize_host_str(host)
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

    def is_unspecified_host(host):
        h = normalize_host_str(host)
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

    def is_stream_socket(sock):
        try:
            stype = getattr(sock, "type", None)
        except Exception:
            return False
        if isinstance(stype, bool) or not isinstance(stype, int):
            return False
        return (stype & sock_type_mask) == socket.SOCK_STREAM

    def canonical_connect_host(host, family, is_stream):
        h = normalize_host_str(host)
        if not h or "%" in h:
            return (None, False)
        if h.lower() == "localhost":
            return (("::1" if family == socket.AF_INET6 else "127.0.0.1"), True)
        try:
            ip = ipaddress.ip_address(h)
        except ValueError:
            return (None, False)
        mapped = getattr(ip, "ipv4_mapped", None)
        if mapped is not None:
            if mapped.is_loopback:
                return (str(mapped), True)
            if mapped.is_unspecified:
                if unspecified_connect_platform_ok and is_stream:
                    return (str(mapped), False)
                return (None, False)
        if ip.is_loopback:
            if isinstance(ip, ipaddress.IPv6Address):
                return ("::1", True)
            return (str(ip), True)
        if ip.is_unspecified:
            if unspecified_connect_platform_ok and is_stream:
                if isinstance(ip, ipaddress.IPv6Address):
                    return ("::", False)
                return (str(ip), False)
            return (None, False)
        return (None, False)

    def connect_target(args):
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
        host, is_loopback = canonical_connect_host(addr[0], family, is_stream_socket(sock))
        if host is None:
            return None
        port = addr[1]
        if isinstance(port, bool) or not isinstance(port, int) or port < 0 or port > 65535:
            return None
        if ":" not in host:
            family = socket.AF_INET
        return (family, host, port, is_loopback)

    def probe_is_refused(family, host, port):
        import select
        if getattr(probing, "depth", 0):
            return False
        probing.depth = 1
        try:
            try:
                raw = _raw_socket.socket(family, _raw_socket.SOCK_STREAM)
                if isinstance(raw, int):
                    owned = socket.socket(family, socket.SOCK_STREAM, fileno=raw)
                    connector, fd = owned, owned.fileno()
                else:
                    connector, fd, owned = raw, raw.fileno(), raw
            except (OSError, TypeError, ValueError, AttributeError):
                return False
            try:
                connector.setblocking(False)
                err = None
                try:
                    connector.connect((host, port))
                except OSError as exc:
                    err = exc.errno
                einprog = getattr(errno, "EINPROGRESS", 115)
                ealready = getattr(errno, "EALREADY", 114)
                ewould = getattr(errno, "EWOULDBLOCK", errno.EAGAIN)
                eisconn = getattr(errno, "EISCONN", 106)
                if err is None or err in (einprog, ealready, ewould, errno.EAGAIN):
                    _, writable, _ = select.select([], [fd], [], 0.05)
                    if not writable:
                        return False
                    err = owned.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR)
                if err in (0, eisconn):
                    return False
                return err == errno.ECONNREFUSED
            except OSError:
                return False
            finally:
                try:
                    owned.close()
                except OSError:
                    pass
        finally:
            probing.depth = 0

    def is_noname(exc):
        if not isinstance(exc, OSError):
            return False
        if eai_noname is not None and exc.errno == eai_noname:
            return True
        if eai_nodata is not None and exc.errno == eai_nodata:
            return True
        return False

    def host_of_getaddrinfo(args):
        if not args:
            return None
        h = args[0]
        if isinstance(h, bytes):
            try:
                h = h.decode("ascii")
            except UnicodeDecodeError:
                return None
        if not isinstance(h, str) or not h.strip():
            return None
        return h.strip()

    def to_text_arg(val):
        if isinstance(val, bytes):
            try:
                return os.fsdecode(val)
            except Exception:
                return repr(val)
        if isinstance(val, str):
            return val
        return str(val)

    def trunc_str(val, limit=max_str_len):
        if len(val) > limit:
            return val[:limit - 3] + "..."
        return val

    def format_host_port(host_str, port):
        if ":" in host_str:
            return "[%s]:%s" % (host_str, port)
        return "%s:%s" % (host_str, port)

    def parse_port_or_unix(addr_str):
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

    def socket_event_info(args):
        sock = args[0] if args else None
        addr = args[1] if len(args) > 1 else None
        try:
            family = getattr(sock, "family", None)
        except Exception:
            family = None
        if (af_unix is not None and family == af_unix) or (family is None and isinstance(addr, (str, bytes))):
            if isinstance(addr, bytes):
                try:
                    u = "@" + os.fsdecode(addr[1:]) if addr.startswith(b"\x00") else os.fsdecode(addr)
                except Exception:
                    u = repr(addr)
            elif isinstance(addr, str):
                u = "@" + addr[1:] if addr.startswith("\x00") else addr
            else:
                u = repr(addr) if addr is not None else ""
            return (trunc_str(u), False, None, None, u, "")
        if isinstance(addr, tuple) and len(addr) >= 2:
            raw_host = addr[0]
            host_str = to_text_arg(raw_host).strip() if raw_host is not None else ""
            port_val = addr[1]
            port = port_val if (isinstance(port_val, int) and not isinstance(port_val, bool) and 0 <= port_val <= 65535) else None
            loopback = is_loopback_host(host_str)
            local = loopback or is_unspecified_host(host_str)
            addr_str = format_host_port(host_str, port_val) if port is not None else repr(addr)
            return (trunc_str(addr_str), loopback, local, port, None, host_str)
        addr_str = trunc_str(repr(addr)) if addr is not None else ""
        return (addr_str, False, None, None, None, "")

    def subproc_info(args):
        exe = to_path_str(args[0]) if args else None
        argv = args[1] if len(args) > 1 else None
        arg_list = []
        if isinstance(argv, (list, tuple)):
            if not exe and len(argv) > 0:
                exe = to_path_str(argv[0])
            for a in argv[1:1 + max_subproc_args]:
                arg_list.append(trunc_str(to_text_arg(a)))
        elif isinstance(argv, (str, bytes)):
            arg_list.append(trunc_str(to_text_arg(argv)))
        return (trunc_str(exe or "", 300), arg_list)

    def evidence_dedup_key(ev):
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

    def add_evidence_locked(ev):
        ev_list = state["evidence"]
        if len(ev_list) >= max_evidence:
            return None
        dk = evidence_dedup_key(ev)
        if dk in state["evidence_seen"]:
            return None
        state["evidence_seen"].add(dk)
        ev_list.append(ev)
        return ev

    def resolve_pending_binds_locked():
        pending = state["pending_binds"]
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
                state["bound_ports"].add(actual_port)
                if ev_dict is not None:
                    ev_dict["address"] = trunc_str(format_host_port(host_str, actual_port))
                    state["evidence_seen"] = {evidence_dedup_key(e) for e in state["evidence"]}
            else:
                remaining.append(item)
        state["pending_binds"] = remaining

    def wrapped_getaddrinfo(host, port, family=0, type=0, proto=0, flags=0):
        depth = getattr(resolve_in_wrapper, "depth", 0)
        resolve_in_wrapper.depth = depth + 1
        try:
            try:
                result = orig_getaddrinfo(host, port, family, type, proto, flags)
            except OSError as exc:
                name = host_of_getaddrinfo((host,))
                if name and not is_loopback_host(name):
                    noname = is_noname(exc)
                    with resolve_lock:
                        resolve_observed[name] = noname
                    with lock:
                        if noname:
                            state["unresolved"].add("unresolved:" + name)
                        else:
                            state["uncacheable"].add("socket.getaddrinfo")
                            port_str = to_text_arg(port) if port not in (None, 0, "") else ""
                            cause = "%s:%s" % (name, port_str) if port_str else name
                            add_evidence_locked({
                                "reason": "socket.getaddrinfo",
                                "nodeid": subproc_nodeid,
                                "detail": trunc_str("%s (%s)" % (cause, type(exc).__name__)),
                            })
                raise
            name = host_of_getaddrinfo((host,))
            if name and not is_loopback_host(name):
                with resolve_lock:
                    resolve_observed[name] = False
                with lock:
                    state["uncacheable"].add("socket.getaddrinfo")
                    port_str = to_text_arg(port) if port not in (None, 0, "") else ""
                    cause = "%s:%s" % (name, port_str) if port_str else name
                    add_evidence_locked({
                        "reason": "socket.getaddrinfo",
                        "nodeid": subproc_nodeid,
                        "detail": trunc_str(cause),
                    })
            return result
        finally:
            resolve_in_wrapper.depth = depth

    def should_record_env_key(key):
        if not isinstance(key, (str, bytes)):
            return None
        k = os.fsdecode(key) if isinstance(key, bytes) else key
        if not k or k in ignored_env_keys or k.startswith("PTC_") or k.startswith("PYTESTCACHE_"):
            return None
        return k

    def decode_env_key(key):
        if isinstance(key, bytes):
            return os.fsdecode(key)
        return key if isinstance(key, str) else None

    def is_active_env_iter_key(key, decoded=None):
        dk = decoded if decoded is not None else decode_env_key(key)
        if dk is None:
            return False
        stack = getattr(in_hook, "iter_stack", None)
        if stack:
            for slot in reversed(stack):
                if slot[0] is not None and decode_env_key(slot[0]) == dk:
                    slot[0] = None
                    return True
        pending = getattr(in_hook, "pending_listing", None)
        if pending is not None:
            keys, idx = pending
            if idx < len(keys) and decode_env_key(keys[idx]) == dk:
                idx += 1
                in_hook.pending_listing = (keys, idx) if idx < len(keys) else None
                return True
            in_hook.pending_listing = None
        return False

    def env_enum_iter(self):
        stack = getattr(in_hook, "iter_stack", None)
        if stack is None:
            stack = []
            in_hook.iter_stack = stack
        slot = [None]
        unconsumed = []
        completed = False
        stack.append(slot)
        try:
            for k in orig_iter(self):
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
                in_hook.pending_listing = (unconsumed, 0)

    def wrapped_iter(self):
        if done_flag[0] or getattr(in_hook, "active", False):
            return orig_iter(self)
        with lock:
            state["env_reads"].add(env_names_key)
        in_hook.pending_listing = None
        return env_enum_iter(self)

    def wrapped_getitem(self, key):
        if done_flag[0] or getattr(in_hook, "active", False):
            return orig_getitem(self, key)
        k = should_record_env_key(key)
        if k is not None and not is_active_env_iter_key(key, k):
            with lock:
                state["env_reads"].add(k)
        return orig_getitem(self, key)

    def wrapped_contains(self, key):
        if done_flag[0] or getattr(in_hook, "active", False):
            return orig_contains(self, key)
        k = should_record_env_key(key)
        if k is not None:
            in_hook.pending_listing = None
            with lock:
                state["env_reads"].add(k)
        return orig_contains(self, key)

    def stdlib_posix_spawn_code():
        try:
            import subprocess
            meth = subprocess.Popen._posix_spawn
        except (ImportError, AttributeError):
            return None
        return getattr(meth, "__code__", None)

    spawn_code = stdlib_posix_spawn_code()

    def posix_spawn_from_subprocess_popen():
        # Identity with subprocess.Popen._posix_spawn.__code__. Already counted
        # as subprocess.Popen. Missing attribute: never skip.
        if spawn_code is None:
            return False
        try:
            frame = sys._getframe(1)
        except ValueError:
            return False
        while frame is not None:
            if frame.f_code is spawn_code:
                return True
            frame = frame.f_back
        return False

    def audit_hook(event, args):
        if done_flag[0] or getattr(probing, "depth", 0):
            return
        if event.startswith(("socket.", "subprocess.", "os.")) and state["pending_binds"]:
            with lock:
                resolve_pending_binds_locked()
        if event in ("subprocess.Popen", "os.posix_spawn"):
            if event == "os.posix_spawn" and posix_spawn_from_subprocess_popen():
                return
            exe = args[0] if args else None
            env_arg = args[3] if (event == "subprocess.Popen" and len(args) > 3) else (args[2] if (event == "os.posix_spawn" and len(args) > 2) else None)
            exe_str, arg_list = subproc_info(args)
            if is_session_python(exe, env_arg):
                with lock:
                    state["python_spawns"] += 1
                    if len(state["python_spawn_ev"]) < max_evidence:
                        state["python_spawn_ev"].append({
                            "executable": exe_str,
                            "args": arg_list,
                            "nodeid": subproc_nodeid,
                        })
            else:
                with lock:
                    state["uncacheable"].add(event)
                    add_evidence_locked({
                        "reason": event,
                        "nodeid": subproc_nodeid,
                        "executable": exe_str,
                        "args": arg_list,
                    })
            return
        if event in ("os.system", "os.fork") or event.startswith("os.exec"):
            with lock:
                state["uncacheable"].add(event)
                if event.startswith("os.exec"):
                    exe_str, arg_list = subproc_info(args)
                    add_evidence_locked({
                        "reason": event,
                        "nodeid": subproc_nodeid,
                        "executable": exe_str,
                        "args": arg_list,
                    })
                elif event == "os.system":
                    cmd_str = to_text_arg(args[0]) if args else ""
                    add_evidence_locked({
                        "reason": event,
                        "nodeid": subproc_nodeid,
                        "detail": trunc_str(cmd_str),
                    })
                else:
                    add_evidence_locked({
                        "reason": event,
                        "nodeid": subproc_nodeid,
                    })
            return
        if event == "socket.connect":
            target = connect_target(args)
            if target is None:
                addr_str, loopback, local, _, _, _ = socket_event_info(args)
                ev = {
                    "reason": event,
                    "nodeid": subproc_nodeid,
                    "address": addr_str,
                    "loopback": loopback,
                    "self_bound": False,
                }
                if local is not None:
                    ev["local"] = local
                with lock:
                    state["uncacheable"].add(event)
                    add_evidence_locked(ev)
                return
            addr_key = (target[0], target[1], target[2])
            is_loopback = bool(target[3])
            with lock:
                state["loopback"].add(addr_key)
                if len(state["loopback_events"]) < max_evidence:
                    dk = (addr_key, subproc_nodeid)
                    if dk not in state["loopback_ev_seen"]:
                        state["loopback_ev_seen"].add(dk)
                        state["loopback_events"].append((addr_key, subproc_nodeid, format_host_port(target[1], target[2]), is_loopback))
            return
        if event in name_res_events:
            host = args[0] if args else None
            if isinstance(host, bytes):
                try:
                    host = host.decode("ascii")
                except UnicodeDecodeError:
                    host = None
            if not is_loopback_host(host):
                if event == "socket.getaddrinfo" and getattr(resolve_in_wrapper, "depth", 0):
                    return
                if event == "socket.getaddrinfo" and isinstance(host, str):
                    with resolve_lock:
                        obs = resolve_observed.get(host, False)
                    if obs:
                        return
                detail = to_text_arg(host) if host is not None else ""
                if event == "socket.getaddrinfo" and len(args) > 1 and args[1] not in (None, 0, ""):
                    detail = "%s:%s" % (detail, to_text_arg(args[1])) if detail else to_text_arg(args[1])
                with lock:
                    state["uncacheable"].add(event)
                    add_evidence_locked({
                        "reason": event,
                        "nodeid": subproc_nodeid,
                        "detail": trunc_str(detail),
                    })
            return
        if event in sock_addr_events:
            if event == "socket.bind":
                addr_str, loopback, local, port, unix_path, host_str = socket_event_info(args)
                sock = args[0] if args else None
                with lock:
                    resolve_pending_binds_locked()
                    if unix_path is not None:
                        state["bound_unix"].add(unix_path)
                    else:
                        state["uncacheable"].add(event)
                        if port is not None and port > 0:
                            state["bound_ports"].add(port)
                        ev = {
                            "reason": event,
                            "nodeid": subproc_nodeid,
                            "address": addr_str,
                            "loopback": loopback,
                            "self_bound": True,
                        }
                        if local is not None:
                            ev["local"] = local
                        ev_dict = add_evidence_locked(ev)
                        if port == 0 and sock is not None:
                            try:
                                state["pending_binds"].append((weakref.ref(sock), host_str, ev_dict))
                            except TypeError:
                                pass
                return
            if not (af_unix is not None and args and getattr(args[0], "family", None) == af_unix):
                addr_str, loopback, local, _, _, _ = socket_event_info(args)
                ev = {
                    "reason": event,
                    "nodeid": subproc_nodeid,
                    "address": addr_str,
                    "loopback": loopback,
                    "self_bound": False,
                }
                if local is not None:
                    ev["local"] = local
                with lock:
                    state["uncacheable"].add(event)
                    add_evidence_locked(ev)
            return
        if event not in ("open", "os.listdir", "os.scandir"):
            return
        if getattr(in_hook, "active", False):
            return
        in_hook.active = True
        try:
            if not args:
                return
            if event in ("os.listdir", "os.scandir") and is_stdlib_loader_caller():
                return
            raw_path = args[0]
            if event in ("os.listdir", "os.scandir") and raw_path is None:
                raw_path = "."
            path_str = to_path_str(raw_path)
            if not path_str:
                return
            abs_path = os.path.realpath(path_str)
            if not is_repo_path(abs_path):
                return
            with lock:
                if event == "open":
                    mode = args[1] if len(args) > 1 else None
                    flags = args[2] if len(args) > 2 else None
                    if abs_path not in state["reads"] and abs_path not in state["outputs"]:
                        if is_write_open(mode, flags):
                            state["outputs"].add(abs_path)
                        else:
                            state["reads"].add(abs_path)
                else:
                    if abs_path not in state["outputs"]:
                        state["reads"].add(abs_path)
        finally:
            in_hook.active = False

    def finish_record():
        done_flag[0] = True
        with lock:
            resolve_pending_binds_locked()
        unclosed = set()
        for key in list(state["loopback"]):
            family, host, port = key
            if probe_is_refused(family, host, port):
                tok = "closed:[%s]:%s" % (host, port) if ":" in host else "closed:%s:%s" % (host, port)
                state["closed_ports"].add(tok)
            else:
                state["uncacheable"].add("socket.connect")
                unclosed.add(key)
        with lock:
            if unclosed:
                for ev_key, nid, addr_str, is_loopback in list(state["loopback_events"]):
                    if ev_key in unclosed:
                        add_evidence_locked({
                            "reason": "socket.connect",
                            "nodeid": nid,
                            "address": addr_str,
                            "loopback": is_loopback,
                            "local": True,
                            "self_bound": False,
                        })
            bound_ports = state["bound_ports"]
            bound_unix = state["bound_unix"]
            for ev in state["evidence"]:
                reason = ev.get("reason")
                if reason not in ("socket.connect", "socket.bind", "socket.sendto", "socket.sendmsg"):
                    continue
                if reason == "socket.bind":
                    ev["self_bound"] = True
                    continue
                port, unix_path = parse_port_or_unix(ev.get("address") or "")
                if port is not None and port in bound_ports:
                    ev["self_bound"] = True
                elif unix_path is not None and unix_path in bound_unix:
                    ev["self_bound"] = True
                else:
                    ev["self_bound"] = bool(ev.get("self_bound", False))

        imported = set()
        for mod in list(sys.modules.values()):
            fn = getattr(mod, "__file__", None) if mod is not None else None
            if not fn:
                continue
            abs_fn = os.path.realpath(fn)
            if is_repo_path(abs_fn):
                imported.add(rel_repo(abs_fn))

        reads = state["reads"] - state["outputs"]
        rec = {
            "file": subproc_file,
            "pid": os.getpid(),
            "token": token,
            "pythonSpawns": state["python_spawns"],
            "pythonSpawnDetails": list(state["python_spawn_ev"][:max_evidence]),
            "boundPorts": sorted(state["bound_ports"]),
            "boundUnix": sorted(state["bound_unix"]),
            "reads": sorted(rel_repo(p) for p in reads if is_repo_path(p)),
            "outputs": sorted(rel_repo(p) for p in state["outputs"] if is_repo_path(p)),
            "envReads": sorted(state["env_reads"]),
            "importedModules": sorted(imported),
            "closedPorts": sorted(state["closed_ports"]),
            "unresolvedHosts": sorted(state["unresolved"]),
            "uncacheableReasons": sorted(state["uncacheable"]),
            "uncacheableEvidence": list(state["evidence"][:max_evidence]),
        }
        tmp = done_path + ".tmp"
        try:
            with open(tmp, "w", encoding="utf-8") as fh:
                json.dump(rec, fh)
            os.replace(tmp, done_path)
        except OSError:
            pass

    socket.getaddrinfo = wrapped_getaddrinfo
    os._Environ.__getitem__ = wrapped_getitem
    os._Environ.__contains__ = wrapped_contains
    os._Environ.__iter__ = wrapped_iter
    sys.addaudithook(audit_hook)
    atexit.register(finish_record)
    # Keep closure references anchored even if sys.modules["sitecustomize"] is replaced.
    sys._ptc_subproc_tracer = finish_record


_ptc_install_subproc_tracer()
_ptc_chain_sitecustomize()
