"""pytestcache console-script entry point — runs pytest without adding cwd to sys.path."""
import os
import sys

_self_dir = os.path.realpath(os.path.dirname(__file__))
if sys.path:
    _first = sys.path[0]
    try:
        if os.path.realpath(_first if _first else ".") == _self_dir:
            sys.path.pop(0)
    except OSError:
        pass

import pytest

if __name__ == "__main__":
    sys.argv[0] = "pytest"
    sys.exit(pytest.console_main())
