package vcs

import (
	"reflect"
	"testing"
)

func TestSplitCommitRange_Invalid(t *testing.T) {
	_, _, ok := SplitCommitRange("not-a-range")
	if ok {
		t.Error("expected false for invalid range")
	}
	_, _, ok = SplitCommitRange("abc..")
	if ok {
		t.Error("expected false for empty head")
	}
}

func TestChangedFilesOnDefaultInDir_Git(t *testing.T) {
	dir := InitTestRepo(t)
	writeFileForTest(t, dir+"/dirty.txt", "uncommitted")
	files, err := (&GitVCS{}).ChangedFilesOnDefaultInDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []FileChange{{Path: "dirty.txt", Status: "untracked"}}
	if !reflect.DeepEqual(files, want) {
		t.Errorf("ChangedFilesOnDefaultInDir() = %+v, want %+v", files, want)
	}
}

func TestFileStatusInRepo_Git(t *testing.T) {
	dir := InitTestRepo(t)
	writeFileForTest(t, dir+"/new.txt", "x")
	base := GitRun(t, dir, "rev-parse", "HEAD")
	status := (&GitVCS{}).FileStatusInRepo("new.txt", base, dir)
	if status != "untracked" {
		t.Errorf("FileStatusInRepo(untracked) = %q, want untracked", status)
	}
}

func TestGitFileDiff_LiteralBracketPath(t *testing.T) {
	dir := InitTestRepo(t)
	writeFileForTest(t, dir+"/[id].ts", "route\n")
	writeFileForTest(t, dir+"/i.ts", "other\n")
	GitRun(t, dir, "add", "-A")

	hunks, err := (&GitVCS{}).FileDiffUnified("[id].ts", "HEAD", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hunks) != 1 || len(hunks[0].Lines) != 1 || hunks[0].Lines[0].Content != "route" {
		t.Fatalf("diff for [id].ts = %+v, want only the route", hunks)
	}
}

func TestGitFileStatus_LiteralBracketPath(t *testing.T) {
	dir := InitTestRepo(t)
	CommitAtForTest(t, dir, "i.ts", "before\n", "add sibling")
	writeFileForTest(t, dir+"/i.ts", "after\n")
	writeFileForTest(t, dir+"/[id].ts", "route\n")

	for _, base := range []string{"", "HEAD"} {
		if got := (&GitVCS{}).FileStatusInRepo("[id].ts", base, dir); got != "untracked" {
			t.Errorf("FileStatusInRepo([id].ts, %q) = %q, want untracked", base, got)
		}
	}
}

// Git exits 128 when --literal-pathspecs meets GIT_GLOB_PATHSPECS or
// GIT_ICASE_PATHSPECS, so crit must drop those from the environment.
func TestGitLiteralPathspecs_IgnoresGlobalPathspecEnv(t *testing.T) {
	dir := InitTestRepo(t)
	CommitAtForTest(t, dir, "a.txt", "before\n", "add a")
	writeFileForTest(t, dir+"/a.txt", "after\n")

	for _, key := range []string{"GIT_GLOB_PATHSPECS", "GIT_ICASE_PATHSPECS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "1")
			for _, base := range []string{"", "HEAD"} {
				if got := (&GitVCS{}).FileStatusInRepo("a.txt", base, dir); got != "modified" {
					t.Errorf("FileStatusInRepo(a.txt, %q) = %q, want modified", base, got)
				}
			}
			hunks, err := (&GitVCS{}).FileDiffUnified("a.txt", "HEAD", dir, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(hunks) != 1 {
				t.Fatalf("diff for a.txt = %+v, want one hunk", hunks)
			}
		})
	}
}
