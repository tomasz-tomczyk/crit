package github

import (
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/session"
)

func TestBucketCommentsForPush_UnchangedFilesDivertedToOutsideDiff(t *testing.T) {
	cj := session.CritJSON{
		Files: map[string]session.CritJSONFile{
			"changed.go": {
				Status: "modified",
				Comments: []session.Comment{
					{ID: "c1", StartLine: 10, EndLine: 12, Body: "fix diff line"},
				},
			},
			"pkg/caller.go": {
				Status: "unchanged",
				Comments: []session.Comment{
					{ID: "c2", StartLine: 3, EndLine: 5, Body: "update missed caller"},
					{ID: "c3", StartLine: 20, EndLine: 20, Body: "already resolved", Resolved: true},
				},
			},
		},
	}

	b := bucketCommentsForPush(cj, "", false)

	if len(b.Postable) != 1 || b.Postable[0].Path != "changed.go" {
		t.Fatalf("Postable = %+v, want only changed.go", b.Postable)
	}
	if len(b.OutsideDiff) != 1 || b.OutsideDiff[0].Path != "pkg/caller.go" {
		t.Fatalf("OutsideDiff = %+v, want only pkg/caller.go", b.OutsideDiff)
	}
	if b.OutsideDiff[0].Reason != bucketReasonOutsideDiff {
		t.Errorf("Reason = %q, want %q", b.OutsideDiff[0].Reason, bucketReasonOutsideDiff)
	}

	// Never included in GitHub inline review payload.
	ghComments := bucketsToGHComments(b.Postable, nil)
	if len(ghComments) != 1 || ghComments[0]["path"] != "changed.go" {
		t.Fatalf("ghComments = %+v, want only changed.go", ghComments)
	}

	// Dry-run summary & detail surface the skipped outside-diff comment clearly.
	summary := summarizeBuckets(42, b)
	if !strings.Contains(summary, "1 outside-diff") {
		t.Errorf("summarizeBuckets = %q, want '1 outside-diff'", summary)
	}
	dryRun := detailedDryRun(b)
	if !strings.Contains(dryRun, "Outside PR diff (not pushable) (1):") || !strings.Contains(dryRun, "pkg/caller.go:3-5") {
		t.Errorf("detailedDryRun missing outside-diff section:\n%s", dryRun)
	}

	// Orphan export markdown preserves exact path:line anchor.
	md := renderOrphanMarkdown(42, b)
	if !strings.Contains(md, "## Outside PR diff (1)") || !strings.Contains(md, "### pkg/caller.go:3-5") {
		t.Errorf("renderOrphanMarkdown missing outside-diff entry:\n%s", md)
	}
}

func TestBucketCommentsForPush_UnchangedInRangeMode(t *testing.T) {
	cj := session.CritJSON{
		ActiveDiffScope: string(session.DiffScopeLayer),
		Files: map[string]session.CritJSONFile{
			"docs/guide.md": {
				Status: "unchanged",
				Comments: []session.Comment{
					{ID: "c1", StartLine: 15, EndLine: 15, HeadSHA: "abc123", Body: "update docs"},
				},
			},
		},
	}

	b := bucketCommentsForPush(cj, "abc123", true)
	if len(b.Postable) != 0 {
		t.Errorf("expected 0 postable in range mode for unchanged file, got %d", len(b.Postable))
	}
	if len(b.OutsideDiff) != 1 || b.OutsideDiff[0].Path != "docs/guide.md" {
		t.Errorf("OutsideDiff = %+v, want docs/guide.md", b.OutsideDiff)
	}
}
