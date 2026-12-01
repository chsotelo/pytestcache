from pathlib import Path

OUT_FILE = Path(__file__).resolve().parent.parent / "output" / "generated.txt"


def test_write_then_read_output():
    OUT_FILE.parent.mkdir(parents=True, exist_ok=True)
    OUT_FILE.write_text("generated-value", encoding="utf-8")
    assert OUT_FILE.read_text(encoding="utf-8") == "generated-value"
