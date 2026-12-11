package dotenv

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	text := "\xef\xbb\xbf# comment\r\n" +
		"\n" +
		"export A=  plain value  # trailing comment\n" +
		"B='single #not comment \\n'\n" +
		"C=\"tab\\there \\\"q\\\" back\\\\slash\"\n" +
		"D=\"line one\nline two\"\n" +
		"E=url#fragment\n" +
		"no equals here\n" +
		"1BAD=x\n" +
		"=x\n" +
		"F='unterminated\n" +
		"G=\"never closed\n" +
		"A=second\n"
	got := Parse(text)
	wantVars := []Var{
		{"A", "second"},
		{"B", `single #not comment \n`},
		{"C", "tab\there \"q\" back\\slash"},
		{"D", "line one\nline two"},
		{"E", "url#fragment"},
	}
	if !reflect.DeepEqual(got.Vars, wantVars) {
		t.Errorf("vars:\n got %q\nwant %q", got.Vars, wantVars)
	}
	lines := []int{}
	for _, inv := range got.Invalid {
		lines = append(lines, inv.Line)
		if inv.Reason == "" {
			t.Errorf("line %d without reason", inv.Line)
		}
	}
	if !reflect.DeepEqual(lines, []int{9, 10, 11, 12, 13}) {
		t.Errorf("invalid lines %v (%+v)", lines, got.Invalid)
	}
	if e := Parse(""); e.Vars == nil || e.Invalid == nil || len(e.Vars) != 0 {
		t.Error("empty input should give empty, non-nil lists")
	}
}

func TestValidKey(t *testing.T) {
	for k, want := range map[string]bool{"A": true, "_x9": true, "NEXT_PUBLIC_X": true, "9A": false, "A-B": false, "": false, "Ä": false} {
		if ValidKey(k) != want {
			t.Errorf("ValidKey(%q) != %v", k, want)
		}
	}
}
