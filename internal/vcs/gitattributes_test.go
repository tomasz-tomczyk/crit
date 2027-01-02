package vcs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseGeneratedRules_MissingFile(t *testing.T) {
	dir := t.TempDir()
	rules, err := ParseGeneratedRules(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rules) != 0 {
		t.Fatalf("expected no rules, got %d", len(rules))
	}
}

func TestParseGeneratedRules_CommentsAndBlanks(t *testing.T) {
	dir := t.TempDir()
	contents := `
# this is a comment
   # indented comment

*.pb.go linguist-generated
`
	writeGitattributes(t, dir, contents)
	rules, err := ParseGeneratedRules(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(rules))
	}
	if rules[0].pattern != "*.pb.go" || rules[0].negate {
		t.Fatalf("unexpected rule: %+v", rules[0])
	}
}

func TestParseGeneratedRules_IgnoresOtherAttributes(t *testing.T) {
	dir := t.TempDir()
	writeGitattributes(t, dir, "*.go linguist-language=Go\n*.bin linguist-vendored\n")
	rules, err := ParseGeneratedRules(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rules) != 0 {
		t.Fatalf("expected 0 rules, got %d", len(rules))
	}
}

func TestIsGenerated(t *testing.T) {
	tests := []struct {
		name     string
		attrs    string
		path     string
		expected bool
	}{
		{"empty rules", "", "foo.go", false},
		{"basename glob", "*.pb.go linguist-generated\n", "api/foo.pb.go", true},
		{"basename glob negative", "*.pb.go linguist-generated\n", "foo.go", false},
		{"directory glob", "**/generated/** linguist-generated\n", "src/generated/file.go", true},
		{"directory glob no match", "**/generated/** linguist-generated\n", "src/handwritten/file.go", false},
		{"exact path", "vendor/foo.go linguist-generated\n", "vendor/foo.go", true},
		{"trailing slash", "dist/ linguist-generated\n", "dist/bundle.js", true},
		{"trailing slash no match", "dist/ linguist-generated\n", "src/bundle.js", false},
		{"negation overrides", "*.pb.go linguist-generated\napi/keep.pb.go -linguist-generated\n", "api/keep.pb.go", false},
		{"order matters earlier wins not", "api/keep.pb.go -linguist-generated\n*.pb.go linguist-generated\n", "api/keep.pb.go", true},
		{"linguist-generated=true form", "foo.go linguist-generated=true\n", "foo.go", true},
		{"linguist-generated=false form", "*.pb.go linguist-generated\nfoo.pb.go linguist-generated=false\n", "foo.pb.go", false},
		// "**" matches whole path segments only (git check-attr semantics):
		// it must not bleed into the text of an adjacent segment.
		{"doublestar leading zero dirs", "**/foo linguist-generated\n", "foo", true},
		{"doublestar leading nested", "**/foo linguist-generated\n", "x/y/foo", true},
		{"doublestar leading no suffix bleed", "**/foo linguist-generated\n", "barfoo", false},
		{"doublestar leading no prefix bleed", "**/foo linguist-generated\n", "xfoo", false},
		{"doublestar leading nested no bleed", "**/foo linguist-generated\n", "x/barfoo", false},
		{"doublestar middle zero dirs", "a/**/b linguist-generated\n", "a/b", true},
		{"doublestar middle one dir", "a/**/b linguist-generated\n", "a/x/b", true},
		{"doublestar middle deep", "a/**/b linguist-generated\n", "a/x/y/b", true},
		{"doublestar middle no partial segment", "a/**/b linguist-generated\n", "a/xb", false},
		{"doublestar middle no suffix bleed", "a/**/b linguist-generated\n", "a/x/zb", false},
		{"doublestar trailing nested", "a/** linguist-generated\n", "a/x/y/b", true},
		{"doublestar trailing no match outside", "a/** linguist-generated\n", "x/a/b", false},
		{"doublestar non-segment is plain stars", "a**/b linguist-generated\n", "axx/xb", false},
		{"doublestar non-segment matches like star", "a**/b linguist-generated\n", "axx/b", true},
		{"doublestar middle end anchored", "a/**/b linguist-generated\n", "a/x/b/c", false},
		{"doublestar alone matches all", "** linguist-generated\n", "x/y/z.go", true},
		{"triplestar segment is recursive", "***/foo linguist-generated\n", "x/y/foo", true},
		{"doublestar repeated segments", "a/**/**/b linguist-generated\n", "a/b", true},
		{"doublestar both sides nested", "**/x/** linguist-generated\n", "p/x/q", true},
		{"doublestar both sides not the dir", "**/x/** linguist-generated\n", "x", false},
		{"basename doublestar stays in segment", "foo** linguist-generated\n", "foo/bar", false},
		{"basename doublestar nested", "foo** linguist-generated\n", "d/foobar", true},
		// A leading slash anchors the pattern to the repo root, as in git check-attr;
		// a trailing slash keeps crit's match-anything-under-dir behaviour.
		{"leading slash glob at root", "/gen/*.go linguist-generated\n", "gen/a.go", true},
		{"leading slash glob not nested", "/gen/*.go linguist-generated\n", "sub/gen/a.go", false},
		{"leading slash name at root", "/top.pb.go linguist-generated\n", "top.pb.go", true},
		{"leading slash name not nested", "/top.pb.go linguist-generated\n", "sub/top.pb.go", false},
		{"leading slash dir at root", "/dist/ linguist-generated\n", "dist/bundle.js", true},
		{"leading slash dir not nested", "/dist/ linguist-generated\n", "sub/dist/bundle.js", false},
		{"non-ASCII directory", "généré/** linguist-generated\n", "généré/a.go", true},
		{"non-ASCII basename glob", "*_自動生成.go linguist-generated\n", "api/types_自動生成.go", true},
		{"non-ASCII no match", "généré/** linguist-generated\n", "genere/a.go", false},
		// Git wants quotes around a pattern with spaces, with C-style escapes.
		{"quoted pattern with a space", "\"My App/gen/*.cs\" linguist-generated\n", "My App/gen/a.cs", true},
		{"quoted pattern no match", "\"My App/gen/*.cs\" linguist-generated\n", "My App/src/a.cs", false},
		{"quoted pattern with octal escapes", `"g\303\251n/**" linguist-generated`, "gén/a.go", true},
		{"quoted pattern negated", "*.cs linguist-generated\n\"My App/*.cs\" -linguist-generated\n", "My App/a.cs", false},
		{"unpaired quote is literal", "\"a linguist-generated\n", `"a`, true},
		{"character class", "*.pb.[ch] linguist-generated\n", "api/foo.pb.h", true},
		{"character class no match", "*.pb.[ch] linguist-generated\n", "api/foo.pb.go", false},
		{"character class range", "[0-9][0-9]_init.sql linguist-generated\n", "db/07_init.sql", true},
		{"character class negated with !", "gen[!0-9].go linguist-generated\n", "gen1.go", false},
		{"character class negated with ^", "gen[^0-9].go linguist-generated\n", "gena.go", true},
		{"negated character class no slash", "a[!b]c linguist-generated\n", "a/c", false},
		{"character class range no slash", "x/a[+-9]c linguist-generated\n", "x/a/c", false},
		{"character class starting with a bracket", "a[]b]c linguist-generated\n", "a]c", true},
		{"named character class", "v[[:digit:]].ts linguist-generated\n", "v2.ts", true},
		{"unclosed character class", "a[b linguist-generated\n", "a[b", false},
		{"escaped bracket", `app/\[id\]/*.ts linguist-generated`, "app/[id]/a.ts", true},
		{"escaped star", `a\*.ts linguist-generated`, "ab.ts", false},
		{"unspecified overrides", "*.pb.go linguist-generated\nkeep.pb.go !linguist-generated\n", "keep.pb.go", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.attrs != "" {
				writeGitattributes(t, dir, tt.attrs)
			}
			rules, err := ParseGeneratedRules(dir)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := IsGenerated(tt.path, rules); got != tt.expected {
				t.Fatalf("IsGenerated(%q) = %v, want %v", tt.path, got, tt.expected)
			}
		})
	}
}

func writeGitattributes(t *testing.T, dir, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte(contents), 0o644); err != nil {
		t.Fatalf("writing .gitattributes: %v", err)
	}
}
