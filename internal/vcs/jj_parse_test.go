package vcs

import "testing"

func TestParseJJDiffSummary(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []FileChange
	}{
		{name: "empty", input: "", want: nil},
		{name: "modified", input: "M src/main.go", want: []FileChange{{Path: "src/main.go", Status: "modified"}}},
		{name: "added", input: "A new file.txt", want: []FileChange{{Path: "new file.txt", Status: "added"}}},
		{name: "deleted", input: "D old.go", want: []FileChange{{Path: "old.go", Status: "deleted"}}},
		{name: "rename whole path", input: "R {old.txt => new.txt}", want: []FileChange{{Path: "new.txt", OldPath: "old.txt", Status: "renamed"}}},
		{name: "rename shared prefix", input: "R src/{old.go => new.go}", want: []FileChange{{Path: "src/new.go", OldPath: "src/old.go", Status: "renamed"}}},
		{
			name:  "mixed",
			input: "M app.go\r\nA docs/plan.md\nR {a.txt => b.txt}\nD gone.txt",
			want: []FileChange{
				{Path: "app.go", Status: "modified"},
				{Path: "docs/plan.md", Status: "added"},
				{Path: "b.txt", OldPath: "a.txt", Status: "renamed"},
				{Path: "gone.txt", Status: "deleted"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseJJDiffSummary(tt.input)
			assertFileChangesEqual(t, got, tt.want)
		})
	}
}

func TestParseJJDiffStat(t *testing.T) {
	got := parseJJDiffStat(`diff --git a/app.go b/app.go
--- a/app.go
+++ b/app.go
@@ -1 +1 @@
--- old
+++ new
@@ -8,0 +9 @@
+more
diff --git a/gone.txt b/gone.txt
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-removed
`)
	want := map[string]NumstatEntry{
		"app.go":   {Additions: 2, Deletions: 1},
		"gone.txt": {Deletions: 1},
	}
	assertNumstatEqual(t, got, want)
}
