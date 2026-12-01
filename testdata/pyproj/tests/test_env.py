import os


def test_reads_env():
    val = os.environ.get("MYAPP_MODE", "mode-default")
    assert val.startswith("mode-")
