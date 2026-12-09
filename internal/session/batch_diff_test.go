package session

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// batchingVCS adds vcs.BatchFileDiffer to diffCountingVCS. Its batch result
// leaves out `omit`, as a backend does for a file it can't find in the
// combined output.
type batchingVCS struct {
	*diffCountingVCS
	omit       string
	fail       error
	batches    int
	batchPaths [][]string
}

func (v *batchingVCS) FileDiffsUnifiedCtx(ctx context.Context, paths []string, baseRef, dir string, ignoreWhitespace bool) (map[string][]vcs.DiffHunk, error) {
	v.batches++
	v.batchPaths = append(v.batchPaths, slices.Clone(paths))
	if v.fail != nil {
		return nil, v.fail
	}
	out := map[string][]vcs.DiffHunk{}
	for _, p := range paths {
		if p == v.omit {
			continue
		}
		h, err := v.GitVCS.FileDiffUnifiedCtx(ctx, p, baseRef, dir, ignoreWhitespace)
		if err != nil {
			return nil, err
		}
		out[p] = h
	}
	return out, nil
}

// FileDiffUnified counts too: RefreshDiffs diffs through it.
func (v *batchingVCS) FileDiffUnified(path, baseRef, dir string, ignoreWhitespace bool) ([]vcs.DiffHunk, error) {
	return v.FileDiffUnifiedCtx(context.Background(), path, baseRef, dir, ignoreWhitespace)
}

// newBatchDiffRepo makes a feature branch that modifies three files, adds one
// and deletes one.
func newBatchDiffRepo(t *testing.T) {
	t.Helper()
	dir := initTestRepo(t)
	setHome(t, t.TempDir())
	for _, f := range []string{"a.go", "b.go", "c.go", "gone.go"} {
		writeFile(t, filepath.Join(dir, f), "package sample\n\nfunc "+strings.TrimSuffix(f, ".go")+"() {}\n")
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-m", "base files")
	gitT(t, dir, "checkout", "-b", "feature")
	for _, f := range []string{"a.go", "b.go", "c.go"} {
		writeFile(t, filepath.Join(dir, f), "package sample\n\nfunc changed_"+strings.TrimSuffix(f, ".go")+"() {}\n")
	}
	writeFile(t, filepath.Join(dir, "new.go"), "package sample\n")
	gitT(t, dir, "rm", "-q", "gone.go")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-m", "branch change")
	chdirForTest(t, dir)
}

// A backend with a batch diff diffs every eager modified file in one call at
// session start and on refresh, and a file missing from the batch is still
// diffed, on its own. The hunks match a session built without batching.
func TestNewGitSession_BatchesEagerDiffs(t *testing.T) {
	newBatchDiffRepo(t)

	plain, err := NewGitSession(&vcs.GitVCS{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, plain)

	v := &batchingVCS{diffCountingVCS: &diffCountingVCS{GitVCS: &vcs.GitVCS{}}, omit: "c.go"}
	sess, err := NewGitSession(v, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, sess)

	if v.batches != 1 {
		t.Fatalf("batch diff ran %d times at session start, want 1", v.batches)
	}
	if got, want := v.batchPaths[0], []string{"a.go", "b.go", "c.go"}; !reflect.DeepEqual(got, want) {
		t.Errorf("batch paths = %v, want %v (new and deleted files take no VCS diff)", got, want)
	}
	if n := v.diffs.Load(); n != 1 {
		t.Errorf("per-file diffs = %d, want 1 (only c.go, which the batch left out)", n)
	}
	assertSameHunks(t, sess, plain)

	v.batches, v.batchPaths = 0, nil
	v.diffs.Store(0)
	sess.RefreshDiffs()
	if v.batches != 1 || v.diffs.Load() != 1 {
		t.Errorf("RefreshDiffs: %d batches and %d per-file diffs, want 1 and 1", v.batches, v.diffs.Load())
	}
	assertSameHunks(t, sess, plain)
}

// A failed batch falls back to one diff per file, with the same hunks.
func TestNewGitSession_BatchErrorDiffsEachFile(t *testing.T) {
	newBatchDiffRepo(t)

	plain, err := NewGitSession(&vcs.GitVCS{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, plain)

	v := &batchingVCS{diffCountingVCS: &diffCountingVCS{GitVCS: &vcs.GitVCS{}}, fail: errors.New("jj failed")}
	sess, err := NewGitSession(v, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, sess)

	if v.batches != 1 {
		t.Fatalf("batch diff ran %d times, want 1", v.batches)
	}
	if n := v.diffs.Load(); n != 3 {
		t.Errorf("per-file diffs = %d, want 3 (every file the failed batch held)", n)
	}
	assertSameHunks(t, sess, plain)
}

func assertSameHunks(t *testing.T, got, want *Session) {
	t.Helper()
	if len(got.Files) != len(want.Files) {
		t.Fatalf("%d files, want %d", len(got.Files), len(want.Files))
	}
	for i, f := range got.Files {
		w := want.Files[i]
		if f.Path != w.Path {
			t.Fatalf("file %d = %s, want %s", i, f.Path, w.Path)
		}
		if !reflect.DeepEqual(f.DiffHunks, w.DiffHunks) {
			t.Errorf("%s: hunks %+v, want %+v", f.Path, f.DiffHunks, w.DiffHunks)
		}
	}
}
