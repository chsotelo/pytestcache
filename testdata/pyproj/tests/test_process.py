import subprocess


def test_spawns_process():
    res = subprocess.run(
        ["sh", "-c", "echo ok"],
        capture_output=True,
        text=True,
        check=True,
    )
    assert res.stdout.strip() == "ok"
