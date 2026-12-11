package dotenv

import (
	"reflect"
	"strings"
	"testing"
)

// The shape of a real example file: a header, decorated section titles,
// a comment in the middle of a run, a multi-line comment, trailing
// comments, quotes, export, a commented-out variable and a footer.
const realExample = `# ==========================================
# Example settings. Copy to .env and fill in.
# ==========================================

# --- Core ---
APP_ENV=local
export NODE_ENV=development


# Postgres 17 (dev and production use different databases)
DATABASE_URL="postgres://postgres:CHANGE_ME@localhost:5432/game_dev"

### Analytics and errors
NEXT_PUBLIC_POSTHOG_KEY=
# KPI-01: server-side forwarding.
# Empty = analytics stay in our own database.
POSTHOG_KEY= # leave empty in dev
POSTHOG_HOST='https://eu.posthog.com' # region host
SECRET="has # inside" # ** signs sessions **
TAGGED=a#b
# OLD_KEY=commented out
#
APP_ENV=duplicate

# | Forbidden everywhere (D8): OPENAI_API_KEY |
`

func TestParseExample(t *testing.T) {
	c := func(s string) ExampleLine { return ExampleLine{Kind: LineComment, Text: s} }
	b := ExampleLine{Kind: LineBlank}
	v := func(name, example, comment string) ExampleLine {
		return ExampleLine{Kind: LineVariable, Name: name, Example: example, Comment: comment}
	}
	want := []ExampleLine{
		c("Example settings. Copy to .env and fill in."),
		b,
		c("Core"),
		v("APP_ENV", "local", ""),
		v("NODE_ENV", "development", ""),
		b,
		c("Postgres 17 (dev and production use different databases)"),
		v("DATABASE_URL", "postgres://postgres:CHANGE_ME@localhost:5432/game_dev", ""),
		b,
		c("Analytics and errors"),
		v("NEXT_PUBLIC_POSTHOG_KEY", "", ""),
		c("KPI-01: server-side forwarding."),
		c("Empty = analytics stay in our own database."),
		v("POSTHOG_KEY", "", "leave empty in dev"),
		v("POSTHOG_HOST", "https://eu.posthog.com", "region host"),
		v("SECRET", "has # inside", "signs sessions"),
		v("TAGGED", "a#b", ""),
		c("OLD_KEY=commented out"),
		b,
		c("Forbidden everywhere (D8): OPENAI_API_KEY"),
	}
	for _, nl := range []string{"\n", "\r\n"} {
		got := ParseExample(strings.ReplaceAll(realExample, "\n", nl))
		if !reflect.DeepEqual(got, want) {
			for _, l := range got {
				t.Logf("%+v", l)
			}
			t.Fatalf("lines differ (newline %q)", nl)
		}
	}
	if names := ExampleNames(want); !reflect.DeepEqual(names, []string{"APP_ENV", "NODE_ENV", "DATABASE_URL", "NEXT_PUBLIC_POSTHOG_KEY", "POSTHOG_KEY", "POSTHOG_HOST", "SECRET", "TAGGED"}) {
		t.Fatalf("names %v", names)
	}
	// Parse reads the same file the usual way: the last value wins, and
	// the commented-out variable is not one.
	res := Parse(realExample)
	if len(res.Vars) != 8 || res.Vars[0].Value != "duplicate" || len(res.Invalid) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestParseExampleMultiLineAndInvalid(t *testing.T) {
	text := "\n\n# top\nKEY=\"line one\nline two\" # note\nnot a variable\n1BAD=x\n\nLAST=1\n\n\n"
	want := []ExampleLine{
		{Kind: LineComment, Text: "top"},
		{Kind: LineVariable, Name: "KEY", Example: "line one\nline two", Comment: "note"},
		{Kind: LineBlank},
		{Kind: LineVariable, Name: "LAST", Example: "1"},
	}
	if got := ParseExample(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}

func TestCommentText(t *testing.T) {
	for in, want := range map[string]string{
		"# --- Auth ---":           "Auth",
		"## Auth":                  "Auth",
		"# ===== Database =====":   "Database",
		"# ─── Mail ───":           "Mail",
		"# * Note *":               "Note",
		"# -1 disables the limit.": "-1 disables the limit.",
		"# __NEXT_DATA__ size":     "__NEXT_DATA__ size",
		"# Use a, b; or c!":        "Use a, b; or c!",
		"#":                        "",
		"# ==========":             "",
		"# ----- -----":            "",
	} {
		if got := CommentText(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
