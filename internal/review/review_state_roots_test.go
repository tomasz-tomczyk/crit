package review

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

// Comment and branch lookups find reviews in every state root, not only the
// one in use.
func TestWalkReviewIdentities_EveryStateRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home := t.TempDir()
	testutil.SetHome(t, home) // seeds ~/.crit
	xdg := filepath.Join(home, ".local", "state", "crit", "reviews", "aaaaaaaaaaaa")
	legacy := filepath.Join(home, ".crit", "reviews", "bbbbbbbbbbbb")
	for _, dir := range []string{xdg, legacy} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"branch":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var visited []string
	if err := walkReviewIdentities(func(identity string, _ []byte) error {
		visited = append(visited, identity)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(visited)
	want := []string{xdg, legacy}
	sort.Strings(want)
	if len(visited) != 2 || visited[0] != want[0] || visited[1] != want[1] {
		t.Fatalf("visited %q, want %q", visited, want)
	}
}
