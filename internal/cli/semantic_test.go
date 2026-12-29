package cli

import (
	"strings"
	"testing"
)

func TestInstructionDiffHunks(t *testing.T) {
	before := "outside\na\nb\nfirst\nc\nd\ne\nsecond\nf\ng\nomit\nh\ni\nj\nlast\nk\nl\noutside\n"
	after := strings.NewReplacer("first", "one\nextra", "second", "two", "last", "three").Replace(before)
	if got := instructionDiff(before, after, false); got != "Instructions changed (+4/-3)" {
		t.Fatal(got)
	}
	const want = `Instructions changed (+4/-3)
--- saved
+++ desired
@@ -2,9 +2,10 @@
 a
 b
-first
+one
+extra
 c
 d
 e
-second
+two
 f
 g
@@ -13,5 +14,5 @@
 i
 j
-last
+three
 k
 l`
	if got := instructionDiff(before, after, true); got != want {
		t.Fatalf("expected merged context and exact line numbers, got\n%s", got)
	}
}

func TestInstructionDiffRepeatedLinesAndEOF(t *testing.T) {
	for _, tc := range []struct{ old, next, want string }{
		{"", "a\n", "@@ -0,0 +1,1 @@\n+a"},
		{"a\n", "", "@@ -1,1 +0,0 @@\n-a"},
		{"a\n", "a", "-a\n+a\n\\ No newline at end of file"},
		{"a\nb\na\nb\na\n", "b\na\nb\na\nb\n", "(+1/-1)"},
		{"a\n", "\n\na\n\n", "(+3/-0)"},
		{"a\n", "b\n\u009b\x1b\r\n", `+\u009b\u001b\u000d`},
	} {
		if got := instructionDiff(tc.old, tc.next, true); !strings.Contains(got, tc.want) {
			t.Errorf("want %q in %s", tc.want, got)
		}
	}
	got := instructionDiff(strings.Repeat("same\nold\n", 200), strings.Repeat("same\nnew\n", 200), true)
	if strings.Count(got, "\n-old") != 200 || strings.Count(got, "\n+new") != 200 || strings.Count(got, "\n same") != 200 {
		t.Fatal("long diff was truncated or repeated lines were miscounted")
	}
}

func TestReviewSchemaDistinguishesMissingFromNull(t *testing.T) {
	var out strings.Builder
	writeResourceDiff(&out, object{"kind": "tool", "before": object{"output_schema": object{"const": nil}}, "after": object{"output_schema": object{"default": nil}}})
	got := out.String()
	if !strings.Contains(got, "output schema · const: null") || !strings.Contains(got, "output schema · default: null") {
		t.Fatal(got)
	}
}
