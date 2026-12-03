# pytestcache (`ptc`): a test result cache for pytest

Skip the pytest files whose inputs did not change, the way `go test` does. `ptc` caches each passing test file's result on disk, keyed by the files that file imported, executed and read, and replays it on the next run without starting Python. Edit one module and only the test files that depend on it run again.

A full hit never starts Python. On a miss, the default runner is a warm interpreter that forks one child per test file.

## Quick start

Requirements: macOS or Linux (`amd64` or `arm64`), zsh or bash, Python 3.9+, and a project using pytest 7.4+.

```sh
curl -fsSL https://raw.githubusercontent.com/chsotelo/pytestcache/main/scripts/get.sh | sh
# open a new shell, then:
ptc doctor
```

Then run your tests as usual (`pytest`, `python -m pytest`, `uv run pytest`, `poetry run pytest`, `make test`) in any project and any venv without changing any repository. `ptc explain <file>` says why a file was not cached, `ptc log` shows recent runs, and `PTC_DISABLE=1` turns `ptc` off for one command or one shell.

To install only the `ptc` binary and call `ptc pytest` directly without modifying shell files:

```sh
curl -fsSL https://raw.githubusercontent.com/chsotelo/pytestcache/main/scripts/get.sh | sh -s -- --no-integrations
```

## How it works

1. **Discover.** `ptc` finds the test files pytest would collect, then reuses that list from its own cache, so a full hit never starts Python. A collect that is not a cache hit walks pytest's collection tree without importing test modules, then forks one child per chunk to collect those modules. The serial `pytest --collect-only -q` remains the fallback (Windows, `isolate: false`, threads or sockets at fork, a child that dies, a walk that raises). The reason is printed once and the run log records `discovery_fallback`. Editing a test file re-collects only the files whose content changed. On Python 3.12+ the discovery key hashes each `conftest.py` skeleton and the bodies of its `pytest_*` hooks, so a fixture-body edit does not re-collect. `PTC_DISCOVERY_VERIFY=1` runs the walk and the serial collect and exits 3 if they disagree.
2. **Key.** Each file has two keys. `baseKey` hashes the interpreter, the pytest version, the installed packages, project files (`pyproject.toml`, lockfiles, `conftest.py`, `.env*`, …), cacheable args and the test file. `fullKey` adds the dependency set recorded by the file's last passing run. Lookup reads those sets from a per-repo index (`lookup.idx`) when the file's header validates. The entry JSON is still loaded before a replay. A bad or missing index falls back to the JSON store, and the run rebuilds the index at the end.
3. **Replay or run.** A file whose key matches a stored pass is replayed. The rest run, slowest first. On POSIX the default is the zygote: one process loads plugins and the initial conftests, then forks one child per miss. A file that cannot be isolated runs in one shared pytest process and is stored as `[shared-process]`.
4. **Store.** A pass is stored only when every test in the file passed or was skipped or xfailed, the plugin recorded the file, and nothing made the result depend on something `ptc` cannot track.

Dependencies of a stored pass:

- the static import closure of the test file, resolved inside the repo;
- modules imported while the file was collected;
- the zygote record (repo modules loaded, files and env vars read before the fork), which joins every file;
- functions the file executed: on Python 3.12+ via `sys.monitoring` (`PY_START`, one event per code object, real functions only), and on Python 3.9–3.11 via AST entry probes injected at import time (falling back to whole-file hashes for uninstrumented modules such as assertion-rewritten or `exec`'d files). A module the file imported but did not execute is hashed by its skeleton; an executed function is hashed by its body;
- files the file read, minus files it wrote itself, and env vars it read.

A change inside a function body re-runs the files that executed that function. A change outside any body (the skeleton) re-runs every file that imported the module.

### When a pass is not cached

- a test in the file failed;
- the file spawned a process (`subprocess`, `os.system`, `os.exec*`, `os.fork`);
- the file opened a network connection. A loopback connect (or, on Linux and macOS, a `SOCK_STREAM` connect to the unspecified address `0.0.0.0`, `::`, or `::ffff:0.0.0.0`) is probed after the file: refused is stored as `closed:<host>:<port>` and probed again before replay; anything else is not stored. A loopback or unspecified `bind`, UDP `sendto`, and non-stream unspecified connects are never stored. A non-loopback name whose resolution failed with `EAI_NONAME` (or `EAI_NODATA`) is stored as `unresolved:<host>` and resolved again before replay; a success, a timeout, or any other resolver error is not stored;
- an input changed during the run, or has an mtime later than run start − 2s;
- the plugin did not load, or an order-randomizing plugin is active (`pytest-randomly`, `pytest-random-order`).

`ptc pytest` exits with pytest's code: 0 when everything passed, 1 when a test failed, 4 on a pytest usage error, 5 when no tests were collected.

## Commands

Run pytest through `ptc` from a project directory:

```sh
ptc pytest [pytest args] [paths...]
ptc pytest tests/test_pure.py
ptc pytest -m "not slow"
ptc pytest --changed origin/main          # files affected since origin/main
ptc pytest --no-revalidate                # disable revalidation sampling for one run
PTC_VERBOSE=1 ptc pytest                  # per-phase timings on stderr
PTC_DISABLE=1 ptc pytest                  # plain pytest, no cache
```

| Command | What it does |
| --- | --- |
| `ptc pytest [--no-revalidate] [--changed <base>] [pytest args] [paths...]` | Run pytest with the per-file cache. Exit code matches pytest. A cache hit is re-run with probability `revalidateRate` (default 0.02; `0` disables; `--no-revalidate` disables it for one run) and marked `(revalidated)`. |
| `ptc explain [--json] [--changed <base>] [pytest args] [paths...]` | For each discovered file print `cached` or why it is not, including recorded uncacheable evidence. Does not run pytest. `--json` outputs the structured report. With `--changed`, each file is `affected via <path>` or `not affected`. |
| `ptc verify [pytest args] [paths...]` | Run the selected files for real, ignoring the cache, and compare each outcome with the entry that would have been replayed. A cached pass that now fails is quarantined. Exits 0 only when nothing is stale and nothing failed. |
| `ptc quarantine [--clear <file>] [--clear --all]` | List quarantined files with date and reason. `--clear <file>` releases one; `--clear --all` releases all. |
| `ptc log [-n <runs>] [--anomalies] [--repo <path>] [--json]` | Print the run log (default last 20) as a table. `--anomalies` keeps flagged runs, `--repo` one repository, `--json` the raw lines. |
| `ptc gc` | Run the cache garbage collector now and print what it removed. |
| `ptc stats` | Hits, misses, time saved, entry count and size for this repo. |
| `ptc doctor [--rerun]` | Report binary path and version, transparent-mode shell and Python hook status, and the compatibility verdict (`--rerun` forces a fresh canary run). Exits non-zero with a one-line fix if something is wrong. |
| `ptc clean [--all]` | Delete this repo's cache, or every repo's with `--all`. |
| `ptc version` | Print the `ptc` binary version. |
| `ptc help` | Print CLI usage. |

Supported pytest options are part of the cache path: paths and directories, `-q`, `-v`, `-x`, `-s`, `--tb`, `-p no:cacheprovider`, `-r`, `--color`, `--no-header`, `-m`, `--import-mode`, `--durations`, `--junit-xml`, xdist's `-n` / `--dist loadfile|load|loadscope` / `-p no:xdist`, and, when pytest-timeout is installed, `--timeout` and `--timeout-method` (`signal` or `thread`; the older spelling `--timeout_method` is accepted too). `--timeout` and `--timeout-method` are part of the cache key: a result stored with `--timeout=30` is not replayed for `--timeout=1`. The ini keys `timeout`, `timeout_method` and `timeout_func_only` change the config file hash, so they invalidate every file without a separate key field. `--durations` and `--junit-xml` change what is printed, not the cache key. `--junit-xml` lists every test, cached ones included. `--durations` includes cached tests at their stored duration. Options from `addopts` count the same way. Anything else (`-k`, a node id `file::test`, `--lf`, `--ff`, `--pdb`, `--collect-only`, an unknown flag) is a passthrough: pytest runs unchanged and nothing is cached. `ptc log` prints the reason on a passthrough row.

### `--changed <base>`

pytest has no `--changed`. `ptc` takes the flag itself and strips it before calling pytest.

Changed files are the files changed since the merge base of `HEAD` and `<base>`, plus staged, modified and untracked files (the same set Vitest's git provider uses). A discovered test file is affected when it is itself changed, or when its dependency set contains a changed file. That set is the static import closure, plus the stored deps record of the file when one exists (deps, the conftest chain, files it read). A change to a project file that joins `baseKey` (`pyproject.toml`, lockfiles, `conftest.py`, `.env*`, …) affects every file.

Affected files go through the normal cache path: a cached pass is replayed, the rest run. Unaffected files are skipped and counted in the summary:

```text
2 passed in 0.40s [ptc: 12 cached + 3 run, 380 not affected]
```

`--changed` with no value is a usage error (exit 2). If git fails (not a repository, unknown base), `ptc` prints git's error and exits 2 without running pytest. An empty selection collects no tests, so the exit code is 5, the code pytest uses when no tests are collected.

`ptc explain --changed <base>` lists each file as `affected via <path>` or `not affected`. `<path>` is the changed dependency that selected it.

## Configuration

`ptc` loads and merges JSON config in this order (later files override scalars and append `exclude` and `env`):

1. `~/.config/pytestcache/config.json` and `~/.config/pytestcache/ptc.json` (or `$PYTESTCACHE_CONFIG_DIR`)
2. `<repo-root>/ptc.json`
3. `<project-root>/ptc.json` when it differs from the repo root

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `exclude` | `string[]` | `[]` | Glob patterns of test files that always run and are never cached. |
| `env` | `string[]` | `[]` | Extra environment variable names included in `baseKey`. |
| `isolate` | `bool` | `true` | Fork one child per miss (the zygote). `false` uses one shared pytest process. |
| `normalizeHash` | `bool` | `true` | Hash `.py` files without comments and blank lines. |
| `maxConcurrentRuns` | `int` | `1` | Concurrent `ptc pytest` runs per repository. |
| `maxCacheBytes` | `int64` | `1073741824` (1 GiB) | Per-repository cache size before LRU eviction. |
| `maxAgeDays` | `int` | `30` | Days before an unused cache file expires. |
| `revalidateRate` | `float64` | `0.02` | Probability that a cache hit is re-run. `0` disables it; a value above 1 is clamped to 1. Not part of the cache key. |

`maxCacheBytes`, `maxAgeDays` and `revalidateRate` do not change a cache key.

Example `ptc.json`:

```json
{
  "exclude": ["tests/e2e/**"],
  "env": ["MYAPP_MODE"],
  "isolate": true,
  "normalizeHash": true,
  "maxConcurrentRuns": 1,
  "maxCacheBytes": 1073741824,
  "maxAgeDays": 30,
  "revalidateRate": 0.02
}
```

Environment variables:

| Variable | Effect |
| --- | --- |
| `PTC_DISABLE` | Any value except empty and `0` runs plain pytest. |
| `PTC_VERBOSE` | `1`, `true` or `yes` prints per-phase timings to stderr. |
| `PYTESTCACHE_DIR` | Cache root. Default `~/.cache/pytestcache`. |
| `PYTESTCACHE_CONFIG_DIR` | User config directory. Default `~/.config/pytestcache`. |
| `PYTESTCACHE_REPO_ID` | Repository identity, so clones at different paths share one cache. |
| `PTC_INVOKED_BY` | Recorded in the run log. Unknown values count as `direct`. |
| `PTC_DISCOVERY_VERIFY` | `1` runs the parallel discovery walk and the serial collect and exits 3 if the selected sets differ. |

The run log is `~/.cache/pytestcache/runs.jsonl` (under `PYTESTCACHE_DIR` when set). Every `ptc pytest` and `ptc verify` appends one JSON line.

## Install

### Machine-wide (transparent mode)

```sh
curl -fsSL https://raw.githubusercontent.com/chsotelo/pytestcache/main/scripts/get.sh | sh
```

`get.sh` downloads the prebuilt release archive for your OS and CPU (`darwin`/`linux` × `amd64`/`arm64`) from GitHub Releases, verifies its SHA-256 against `checksums.txt`, and runs `scripts/install.sh`. Arguments after `sh -s --` are passed to `install.sh` (`--no-integrations` installs the binary only); `PYTESTCACHE_VERSION=v1.2.3` pins a release, and `PREFIX` overrides the destination prefix (default `~/.local`).

From a source checkout (requires Go 1.26+):

```sh
./scripts/install.sh
```

The installer verifies the binary before replacing anything, installs it to `${PREFIX:-$HOME/.local}/bin/ptc`, writes the transparent-mode hook to `${PREFIX:-$HOME/.local}/lib/pytestcache/hook/sitecustomize.py` and a copy of `uninstall.sh` to `${PREFIX:-$HOME/.local}/lib/pytestcache/uninstall.sh`, and adds a marked block (`# >>> pytestcache (ptc) >>>` … `# <<< pytestcache (ptc) <<<`) to `~/.zshenv` (or `$ZDOTDIR/.zshenv`) and `~/.bashrc` that prepends the hook directory to `PYTHONPATH`. Re-running `install.sh` is idempotent. Open a new shell and run `ptc doctor` to verify the setup.

### How transparent mode works and what it serves

When `PYTHONPATH` includes the hook directory, Python loads the stdlib-only `sitecustomize.py` hook at startup and chains to any downstream `sitecustomize.py` on `sys.path`. Because it uses `PYTHONPATH` alone (without injecting `PYTEST_ADDOPTS`), environments that strip or overwrite `PYTHONPATH` (`env -i`, `tox`, `nox`, `sudo`, IDE test runners, `python -E`/`-I`) fall back to plain pytest cleanly with no plugin `ImportError`.

- **Served through `ptc pytest`:** real pytest CLI invocations (`pytest`, `py.test`, `python -m pytest`, including via `uv run pytest`, `poetry run pytest`, and `make test`) whose CLI arguments and `PYTEST_ADDOPTS` use only supported options: file/directory paths, `--`, `-q`/`--quiet`/`-qq`, `-v`/`--verbose`/`-vv`, `-x`/`--exitfirst`, `-s`, `--no-header`, `--strict-markers`, `--strict-config`, `--tb`, `--color`, `--import-mode`, `-m`, `-r`, `-p no:*` (including `no:cacheprovider`, `no:xdist`), `--durations`/`--durations-min`, `--junit-xml`/`--junitxml`, (when `pytest-xdist` is installed) `-n`/`--numprocesses` and `--dist loadfile|load|loadscope`, and (when `pytest-timeout` is installed) `--timeout` and `--timeout-method`/`--timeout_method`. User `PYTHONPATH` and `PYTEST_ADDOPTS` are preserved, and `ptc` strips its own hook directory so cache keys match direct `ptc pytest` runs.
- **Passed through silently to plain pytest:** non-pytest Python processes, programmatic `pytest.main()`, `pytester` in-process and subprocess runs, xdist workers, pytest processes spawned by `ptc` and their descendants, Python interpreter flags before `-m` or the script (`-O`, `-W`, `-X`, `-E`, `-I`, `-S`), unsupported options (`-k`, `file::test` node IDs, `--pdb`, `--trace`, `--collect-only`, `--co`, `--lf`, `--ff`, `--sw`, `--fixtures`, `--help`, `-h`, `--version`, `-V`, `-f`, `--looponfail`, `--dist each`, `-p <plugin>` without `no:`, `-n`/`--dist` when `pytest-xdist` is absent, `--timeout` when `pytest-timeout` is absent, unknown flags), missing/non-executable `ptc`, Python < 3.9, pytest < 7.4, and an incompatible canary verdict. `ptc log` shows the reason for each passthrough row.

### Turning it off and uninstalling

Disable transparent mode and `ptc` caching for one command or one shell with `PTC_DISABLE=1`:

```sh
PTC_DISABLE=1 pytest
```

Remove the shell blocks, hook, and binary with:

```sh
~/.local/lib/pytestcache/uninstall.sh                # remove integrations, hook, and ptc binary
~/.local/lib/pytestcache/uninstall.sh --keep-binary  # remove integrations and hook only
```

(`./scripts/uninstall.sh` in a source checkout is the same script.)

## CI

Install only the `ptc` binary in CI (`--no-integrations`), cache `~/.cache/pytestcache` between runs with `actions/cache`, and invoke `~/.local/bin/ptc pytest`:

```yaml
- uses: actions/checkout@v4
- uses: actions/setup-python@v5
  with:
    python-version: "3.12"
- run: pip install -r requirements.txt
- uses: actions/cache@v4
  with:
    path: ~/.cache/pytestcache
    key: pytestcache-${{ runner.os }}-${{ hashFiles('**/uv.lock', '**/poetry.lock', '**/pdm.lock', '**/requirements*.txt', '**/requirements*.lock', '**/Pipfile.lock') }}-${{ github.sha }}
    restore-keys: |
      pytestcache-${{ runner.os }}-${{ hashFiles('**/uv.lock', '**/poetry.lock', '**/pdm.lock', '**/requirements*.txt', '**/requirements*.lock', '**/Pipfile.lock') }}-
      pytestcache-${{ runner.os }}-
- run: curl -fsSL https://raw.githubusercontent.com/chsotelo/pytestcache/main/scripts/get.sh | sh -s -- --no-integrations
- run: ~/.local/bin/ptc pytest
```

On a pull request, run only the files affected since the base branch. Affected files still go through the cache: a cached pass is replayed, the rest run.

```yaml
- run: ~/.local/bin/ptc pytest --changed origin/${{ github.base_ref }}
  if: github.event_name == 'pull_request'
```

Pin a release with `PYTESTCACHE_VERSION=v1.2.3` in the install step environment. `CI` is part of every key, so CI and local runs keep separate entries. Keys use repo-relative paths and content hashes. A pool of self-hosted runners that clones into a different directory per runner should set `PYTESTCACHE_REPO_ID` (for example to `${{ github.repository }}`) so every clone uses the same cache.

## Limits

- **A closed loopback (or local unspecified) port is probed after the file, not while it runs.** The audit hook records the address and does not connect. One probe runs after the file's tests finish, and another before a hit is replayed. `closed:<host>:<port>` means that post-file probe was refused. On Linux and macOS, a `SOCK_STREAM` connect to the unspecified address (`0.0.0.0`, `::`, or the IPv4-mapped `::ffff:0.0.0.0`, canonicalized to `0.0.0.0` or `::`) reaches the local machine and follows the same rule as a loopback connect of that family; on other platforms or for non-stream sockets (such as `SOCK_DGRAM`), and for `bind`, `sendto`, and name resolution, unspecified addresses stay uncacheable / keep their existing behaviour. A service that was listening during the test and stopped before the post-file probe is the gap: the test saw an open port, the cache says closed. A probe error other than `ECONNREFUSED` (timeout, unreachable, permission) is treated as open: the file is not stored, and a stored hit is not replayed.
- **An unresolvable host name is a negative input, like a closed loopback port.** The plugin wraps `socket.getaddrinfo`. A non-loopback host that fails with `EAI_NONAME` (or `EAI_NODATA` where the platform defines it) is stored as `unresolved:<host>`. Before a hit with that dep is replayed, `ptc` resolves the host (`net.DefaultResolver`, 1 s, once per host per run, in parallel). `IsNotFound` keeps the hit. A name that now resolves, a timeout, or any other error drops the hit and the file runs; `ptc explain` says `host <h> now resolves` (or the error). A resolution that succeeds, or that fails any other way, is not stored. A `socket.getaddrinfo` / `gethostbyname` / `gethostbyaddr` audit event for a non-loopback host the wrapper did not observe (C code calling the resolver) is not stored either. The gap is a name that resolves for only part of the run: the stored failure is what the post-file observation saw, and a hit is replayed while the name stays unresolved.
- **Environment enumeration hashes variable names, not values.** When app, `conftest.py`, or settings code (for example `pydantic-settings`) enumerates `os.environ` (`items()`, `values()`, `copy()`, `dict(os.environ)`, or iterating `os.environ` followed by `__getitem__` in the same pass), `ptc` records the sorted set of variable names (`ptc:env-names`, excluding `PTC_*` and `PYTESTCACHE_*`) instead of every variable's value, so volatile shell variables do not bust the cache across shell commands. Adding or removing a variable invalidates the cache. Explicit single-key reads (`os.environ[k]`, `os.environ.get(k)`, `os.getenv(k)`, `k in os.environ`) still invalidate on value changes. Changing the value of a variable that was only read through whole-environment enumeration does not invalidate unless that key is also read explicitly or listed in `ptc.json` `env`.
- **The recorded set is the environment the test interpreter sees**, whether `ptc` was started from the shell or from the transparent hook. In the C/POSIX locale (the default when `LANG` and `LC_ALL` are unset) CPython's PEP 538 coercion sets `LC_CTYPE=C.UTF-8` before user code runs, so the set includes `LC_CTYPE` even when the shell did not export it. `PYTHONCOERCECLOCALE=0` disables that. An `LC_ALL` outside C/POSIX disables it too, because `LC_ALL` wins. `PYTHONUTF8` changes the UTF-8 mode and does not change the set. A `LC_CTYPE` the user exported is kept as exported. On macOS the Python interpreter links CoreFoundation, which adds `__CF_USER_TEXT_ENCODING` at startup when it was not exported. `ptc` is a Go binary and does not, so the set includes the name on macOS even when the `ptc` process lacks it. The value is not invented. A test that only enumerates shares entries between the hook and a direct `ptc pytest`. A test that reads the name (`os.environ.get("__CF_USER_TEXT_ENCODING")`) records whatever this process has: the hook's interpreter has a value, the Go process does not, so crossing forms in a stripped environment misses and the file reruns. That miss is the safe case. Linux is unchanged. A macOS Python build that does not link CoreFoundation would see the name missing; a stored entry that enumerated it misses and the file reruns.
- **Shell bookkeeping names are left out of the enumeration set only.** A shell writes them for itself, and they change without the user changing anything: `_` is the last command's `argv[0]`, rewritten by `exec` and by a `#!/bin/sh` console-script trampoline; `OLDPWD` is unset until the first `cd` and reset by `/bin/sh`; `PS1` is the interactive prompt, set by bash and zsh and dropped by `/bin/sh`; `PS2` is the continuation prompt, with the same interactive-only lifetime; `PS4` is the xtrace prefix, set by an interactive or traced shell and dropped by `/bin/sh`. A test that reads one of these by name (`os.environ.get("PS1")`) still gets a per-variable dependency on its value.
- **Database-backed tests that need a live database stay uncacheable.** A non-local socket, and a loopback or local unspecified socket that accepts the probe, is not stored.
- **A file that writes a path and later reads it** does not hash that path as an input. Paths under the system temp directory and pytest's `tmp_path` base are ignored.
- **On Python 3.11 and older** per-function dependencies use AST entry probes injected at import time; modules loaded outside the probe loader (such as assertion-rewritten or `exec`'d code) fall back to whole-file hashes.
- **Subprocesses**: non-Python subprocesses (`sh`, external binaries) are never cached; Python subprocesses spawned with the session interpreter via `subprocess.Popen` / `os.posix_spawn` are traced via `sitecustomize.py` and fail closed (`subprocess.untraced`) if tracing did not complete.
- **Collection hooks run per file.** A zygote child runs every collection hook over its own file's items only, and a partial `--collect-only` does the same for the paths it names. A `pytest_collection_modifyitems` that deselects by a criterion spanning files therefore sees one file's items, not the whole selection.
- **Warnings under per-file isolation.** Warnings emitted in session setup/config (`pyproject.toml`, root `conftest.py` import/config/`pytest_sessionfinish`), per-file subdir `conftest.py` (`issue_config_time_warning`, `pytest_sessionfinish`), test execution, and 0-selected/deselected file collection (`PytestCollectionWarning`) are captured on cold runs and replayed on warm runs. However, because each test file runs in its own forked child process (like `pytest-xdist`), two cases remain deterministic between cold and warm runs yet can differ in count from single-process plain `pytest`: (1) Python warning filters with per-process deduplication (`default`, `once`, `module`) reset per child process, so an import-time or helper warning from a module loaded after fork fires once per file child rather than once per session; and (2) warnings emitted inside collection hooks (`pytest_collection_modifyitems`) or session-scoped fixtures run in each child process that executes or requests them.

## Known differences from plain pytest

Test outcomes, failing ids and per-test warnings match plain pytest. The count of warnings emitted while importing a shared module can be lower. The zygote imports the application once, before it forks one child per file, so an import-time warning fires in the parent and is not repeated in every child whose collection would have imported that module. Plain pytest, one process, reports it once per module that triggers the import. The same class of difference is what pytest-xdist has. The count is the same on a cold run and on a warm run. `-W error` and `filterwarnings = error` still produce plain pytest's outcomes: the warning becomes a failure in the file that emits it, and that file is not cached as a pass.
- **Passthrough flags** run pytest unchanged and write nothing to the cache.

## Troubleshooting

`ptc log` prints the reason on every passthrough row (the same text `ptc doctor` gives: the unsupported option and where it came from, an incompatible environment, a missing plugin, or `PTC_DISABLE`). `--json` includes it as `passthrough_reason`. Rows written before this field existed stay readable and show no reason.

When a passing file is not cached for an uncacheable reason (such as `socket.connect`, `socket.bind`, `subprocess.Popen`, or `subprocess.untraced`), `ptc explain <file>` prints up to 10 distinct evidence lines from its last run below the summary line:

- **Sockets:** the address (`host:port` or Unix socket path), whether it is `loopback` or `non-loopback` (with `local` in text and `"local": true` in JSON for local unspecified addresses), whether the port or path was `self-bound` by the test process or one of its traced children during the run, and the running test node id (`in <nodeid>`).
- **Subprocesses:** the executable and first arguments (up to 5), plus any untraced reason detail and the test node id.
- **Other reasons:** the identifying cause (such as host/port for `socket.getaddrinfo`, command for `os.system`, or modified path) and the test node id.

`ptc explain --json` returns the same entries and `evidence` array in JSON (`entries[].evidence[]`). Files whose last run was cached or failed, and metadata written before evidence recording was added, print as before without extra evidence lines.

## Compatibility matrix

`ptc` checks minimum supported versions (Python >= 3.9, pytest >= 7.4) and runs a cached one-time behavioural canary (`compat/<key>.json` keyed on pytest version, Python version, sorted installed packages, `ptc` version, and plugin hash) via `ptc doctor` or on first run. When any check fails, `ptc` prints a one-line warning naming the first difference and falls back to running plain `pytest` uncached.

Matrix e2e results on Linux (`research/matrix/setup_matrix.py` provisions the venvs, `research/matrix/run_matrix.sh` runs the e2e suite against each):

| Python | pytest 7.4.4 | pytest 8.4.2 | pytest 9.2.0 | Dep granularity |
| --- | --- | --- | --- | --- |
| 3.9 | Pass | Pass | N/A (pytest 9 requires Python >= 3.10) | Per-function (AST probes) |
| 3.10 | Pass | Pass | Pass | Per-function (AST probes) |
| 3.11 | Pass | Pass | Pass | Per-function (AST probes) |
| 3.12 | Pass | Pass | Pass | Per-function (`sys.monitoring`) |
| 3.13 | Pass | Pass | Pass | Per-function (`sys.monitoring`) |
| 3.14 | Pass | Pass | Pass | Per-function (`sys.monitoring`) |

The same suite passes on macOS with Python 3.11 and 3.13.

## Measured results

Numbers are from two private projects, not from this repository's fixture.

**A FastAPI + SQLAlchemy + Redis backend** (426 test files, about 8,900 tests, 10 cores, Python 3.13):

| Run | Time | Files from cache |
| --- | --- | --- |
| Plain pytest | about 45 s | — |
| `ptc`, empty cache | 26–33 s | 0 of 426 |
| `ptc`, nothing changed | 6.7 s | 415–419 of 426 |
| `ptc`, one function body edited | about 8 s | all but the files that executed it |

Failing ids matched plain pytest in every run. The 7–8 files that always run open a socket or spawn a non-Python process.

**What test files do at run time.** In the backend above, run serially, 402 of 426 files (94%) opened no socket and spawned no process. 20 opened a socket, all to the local test Redis or Postgres ports, and 4 spawned a process. Startup and collection took 33.7 s of 105 s. In a second project (42 executed test files, 261 tests, pytest 9.1, Python 3.11), 0 of 42 files opened a network connection, 1 of 42 spawned a process, and 34 of 42 read repo files at run time, almost all of them files the test had written itself. Startup and collection took 6.4 s of a 32 s run.

**Runner prototype, same backend suite, 10 cores:**

| Runner, full miss | Python 3.11 | Python 3.12 |
| --- | --- | --- |
| Serial, one process | 77.9 s | 61.0 s |
| Project default (xdist `-n auto --dist loadfile`) | 55.6 s | 45.0 s |
| Zygote: warm interpreter, fork per test file, 10 children, slowest file first | 15.0 s | 13.7 s |
| Same zygote, FIFO order | 24.2 s | — |
| One small file: cold pytest vs fork from the warm zygote | 1.9–2.3 s vs 0.048 s | — |

The zygote run produced identical outcomes for all 8,944 tests compared with the serial run (re-checked independently: 0 differences). The 15 s floor is one 10.2 s test file.

**Dependency model, one random executable line of app code edited:**

| Model | Test files re-run |
| --- | --- |
| Static import closure, whole-file hash | 80.3% |
| Files executed at run time, whole-file hash | 79.3% |
| Module skeleton + bodies of the functions the file executed | 44.8% overall, 2.7% for edits inside a function body |

Tracing overhead on a serial 3.12 run: `sys.monitoring` `PY_START` + `DISABLE` per file +4%; coverage.py sysmon +3%; coverage.py ctrace +70%; `LINE` events +101%; `sys.setprofile` (the only option on 3.11) +197%. Inside the zygote, 13.7 s became 13.9 s. 32% of source lines are blank, comments or docstrings.

A persistent third-party preload, measured separately: conftest + app + one file, 1.95 s to 0.74 s. It is not part of this binary.

## License

Licensed under the [Apache License, Version 2.0](LICENSE). See [NOTICE](NOTICE).
