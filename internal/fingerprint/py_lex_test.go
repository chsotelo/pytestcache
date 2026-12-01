package fingerprint

import "testing"

func TestNormalizePythonCommentsAndBlanks(t *testing.T) {
	a := []byte(`# top comment

def add(x, y):
    # inside function
    return x + y   # inline comment

`)
	b := []byte(`def add(x, y):
    return x + y`)
	ra := NormalizePython(a)
	rb := NormalizePython(b)
	if !ra.OK || !rb.OK {
		t.Fatalf("expected both to normalize: ra=%+v rb=%+v", ra, rb)
	}
	if string(ra.Data) != string(rb.Data) {
		t.Fatalf("normalized mismatch:\nA:\n%s\nB:\n%s", ra.Data, rb.Data)
	}
}

func TestNormalizePythonKeepsStringsAndFStrings(t *testing.T) {
	a := []byte(`# comment
def greet(name):
    s1 = "hello # not a comment"
    s2 = f"hi {name!r} # still string {1 + 2:#x}"
    s3 = f"""multi {
        name.upper()  # comment inside fstring expr
    }"""
    raw = r"C:\dir\\" # trailing comment
    return s1 + s2 + s3 + raw
`)
	b := []byte(`def greet(name):
    s1 = "hello # not a comment"
    s2 = f"hi {name!r} # still string {1 + 2:#x}"
    s3 = f"""multi {
        name.upper()  # comment inside fstring expr
    }"""
    raw = r"C:\dir\\"
    return s1 + s2 + s3 + raw
`)
	ra := NormalizePython(a)
	rb := NormalizePython(b)
	if !ra.OK || !rb.OK {
		t.Fatalf("expected OK: ra=%+v rb=%+v", ra, rb)
	}
	if string(ra.Data) != string(rb.Data) {
		t.Fatalf("normalized mismatch:\nA:\n%q\nB:\n%q", ra.Data, rb.Data)
	}

	// Changing a comment inside a string MUST change the normalized output.
	c := []byte(`def greet(name):
    s1 = "hello # CHANGED"
    s2 = f"hi {name!r} # still string {1 + 2:#x}"
    s3 = f"""multi {
        name.upper()  # comment inside fstring expr
    }"""
    raw = r"C:\dir\\"
    return s1 + s2 + s3 + raw
`)
	rc := NormalizePython(c)
	if !rc.OK || string(rc.Data) == string(rb.Data) {
		t.Fatalf("expected string content change to alter normalized output")
	}
}

func TestNormalizePythonPreservesIndentationAndContinuations(t *testing.T) {
	a := []byte("def f():\n    x = 1 + \\\n        2\n    return x\n")
	b := []byte("def f():\n  x = 1 + \\\n      2\n  return x\n")
	ra := NormalizePython(a)
	rb := NormalizePython(b)
	if !ra.OK || !rb.OK {
		t.Fatalf("expected OK: ra=%+v rb=%+v", ra, rb)
	}
	if string(ra.Data) == string(rb.Data) {
		t.Fatalf("expected different indentation to produce different output")
	}
}

func TestNormalizePythonFallbackOnAmbiguity(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"unterminated string", "x = 'abc\n"},
		{"unclosed paren", "x = (1 + 2\n"},
		{"extra close bracket", "x = 1)\n"},
		{"dangling backslash", "x = 1 + \\\n"},
		{"blank after backslash", "x = 1 + \\\n\n2\n"},
		{"encoding cookie", "# -*- coding: latin-1 -*-\nx = 1\n"},
	}
	for _, tc := range cases {
		res := NormalizePython([]byte(tc.src))
		if res.OK {
			t.Errorf("%s: expected OK=false fallback, got OK=true", tc.name)
		}
	}
}
