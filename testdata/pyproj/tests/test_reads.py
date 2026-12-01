from pathlib import Path
from mypkg.math_ops import add

DATA_FILE = Path(__file__).resolve().parent.parent / "data" / "input.txt"


def test_reads_data():
    text = DATA_FILE.read_text(encoding="utf-8").strip()
    assert text.startswith("hello-")
    assert add(1, 2) == 3
