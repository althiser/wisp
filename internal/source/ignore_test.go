package source

import "testing"

func TestIgnoreMatch(t *testing.T) {
	type c struct {
		path  string
		dir   bool
		want  bool
		label string
	}
	cases := []struct {
		text  string
		cases []c
	}{
		{"# comment\n\n*.log\n", []c{
			{"a.log", false, true, "unanchored glob at root"},
			{"x/y/a.log", false, true, "unanchored glob at depth"},
			{"a.txt", false, false, "no match"},
			{"# comment", false, false, "comment is not a pattern"},
		}},
		{"/build\n", []c{
			{"build", true, true, "anchored at root"},
			{"src/build", true, false, "anchored does not match deeper"},
		}},
		{"doc/frotz\n", []c{
			{"doc/frotz", true, true, "middle slash anchors"},
			{"a/doc/frotz", true, false, "middle slash anchors (deeper)"},
		}},
		{"frotz/\n", []c{
			{"frotz", true, true, "dir pattern matches dir"},
			{"a/frotz", true, true, "dir pattern at depth"},
			{"frotz", false, false, "dir pattern skips files"},
		}},
		{"*.env\n!keep.env\n", []c{
			{"a.env", false, true, "ignored"},
			{"keep.env", false, false, "negated"},
			{"sub/keep.env", false, false, "negated at depth"},
		}},
		{"**/foo\n", []c{
			{"foo", true, true, "leading ** zero dirs"},
			{"a/b/foo", false, true, "leading ** many dirs"},
		}},
		{"abc/**\n", []c{
			{"abc", true, false, "trailing ** not the folder itself"},
			{"abc/x", false, true, "trailing ** inside"},
			{"abc/x/y", false, true, "trailing ** deep inside"},
		}},
		{"a/**/b\n", []c{
			{"a/b", false, true, "middle ** zero"},
			{"a/x/b", false, true, "middle ** one"},
			{"a/x/y/b", false, true, "middle ** two"},
			{"a/x/c", false, false, "middle ** no match"},
		}},
		{"\\#hash\n\\!bang\n", []c{
			{"#hash", false, true, "escaped #"},
			{"!bang", false, true, "escaped !"},
		}},
		{"trail\\ \nsp   \n", []c{
			{"trail ", false, true, "escaped trailing space kept"},
			{"sp", false, true, "unescaped trailing spaces dropped"},
		}},
		{"file[0-9].txt\nx[!a].md\n?.js\n", []c{
			{"file3.txt", false, true, "class"},
			{"filex.txt", false, false, "class no match"},
			{"xb.md", false, true, "negated class"},
			{"xa.md", false, false, "negated class no match"},
			{"a.js", false, true, "question mark"},
			{"ab.js", false, false, "question mark one char"},
		}},
		{"*.LOG\nBuild/\n", []c{
			{"debug.log", false, true, "case-insensitive pattern"},
			{"BUILD", true, true, "case-insensitive path"},
		}},
		{"a*b\n", []c{
			{"a/b", false, false, "star does not cross /"},
			{"axxb", false, true, "star"},
		}},
		{"/\n!\n", []c{
			{"x", false, false, "bare slash and bang are ignored"},
		}},
	}
	for _, tc := range cases {
		st := ignoreStack{{rules: parseIgnore(tc.text)}}
		for _, k := range tc.cases {
			if got := st.ignored(k.path, k.dir); got != k.want {
				t.Errorf("%s: %q on %q (dir %v) = %v, want %v", k.label, tc.text, k.path, k.dir, got, k.want)
			}
		}
	}
}

func TestIgnoreNested(t *testing.T) {
	st := ignoreStack{
		{base: "", rules: parseIgnore("*.gen\n/top\n")},
		{base: "pkg", rules: parseIgnore("!keep.gen\n/local\n")},
	}
	for _, k := range []struct {
		path string
		dir  bool
		want bool
	}{
		{"a.gen", false, true},
		{"pkg/a.gen", false, true},
		{"pkg/keep.gen", false, false}, // deeper file wins
		{"keep.gen", false, true},      // nested rule does not reach up
		{"pkg/local", true, true},      // anchored to pkg
		{"local", true, false},
		{"pkg/top", true, false}, // root anchor does not apply in pkg
		{"top", true, true},
	} {
		if got := st.ignored(k.path, k.dir); got != k.want {
			t.Errorf("%q = %v, want %v", k.path, got, k.want)
		}
	}
}

func TestIsEnvFile(t *testing.T) {
	for name, want := range map[string]bool{
		".env": true, ".env.local": true, ".ENV.Production": true,
		".env.example": false, ".env.sample": false, ".env.template": false,
		".envrc": false, "x.env": false, ".env.": false,
	} {
		if got := isEnvFile(name); got != want {
			t.Errorf("isEnvFile(%q) = %v", name, got)
		}
	}
}
