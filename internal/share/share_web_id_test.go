package share

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

// A pull stores crit-web's ids on comments and replies so a later share can
// send them back.
func TestMergeWebCommentsInto_StoresWebIDs(t *testing.T) {
	cj := session.CritJSON{Files: map[string]session.CritJSONFile{}}
	mergeWebCommentsInto(&cj, []WebComment{{
		ID: "wc-1", Body: "from the web", FilePath: "a.md", StartLine: 1, EndLine: 1,
		AuthorDisplayName: "Rev",
		Replies:           []WebReply{{ID: "wr-1", Body: "reply", AuthorDisplayName: "Rev"}},
	}}, nil, nil)
	comments := cj.Files["a.md"].Comments
	if len(comments) != 1 || comments[0].WebID != "wc-1" {
		t.Fatalf("comments = %+v, want web_id wc-1", comments)
	}
	if len(comments[0].Replies) != 1 || comments[0].Replies[0].WebID != "wr-1" {
		t.Errorf("replies = %+v, want web_id wr-1", comments[0].Replies)
	}
}

func TestMergeRepliesIntoComment_StoresWebID(t *testing.T) {
	c := mergeRepliesIntoComment(session.Comment{ID: "c1"}, []WebReply{{ID: "wr-2", Body: "thanks"}})
	if len(c.Replies) != 1 || c.Replies[0].WebID != "wr-2" {
		t.Errorf("replies = %+v, want web_id wr-2", c.Replies)
	}
}

func TestCommentToShareComment_SendsWebID(t *testing.T) {
	c := session.Comment{
		ID: "web-1", Body: "from the web", StartLine: 3, EndLine: 3, WebID: "wc-1",
		Replies: []session.Reply{
			{ID: "r1", Body: "web reply", WebID: "wr-1"},
			{ID: "r2", Body: "local reply"},
		},
	}
	sc := commentToShareComment(c, "a.md", "line", "", "", false, true)
	if sc.WebID != "wc-1" || sc.ExternalID != "web-1" {
		t.Errorf("comment web_id = %q, external_id = %q; want wc-1, web-1", sc.WebID, sc.ExternalID)
	}
	if len(sc.Replies) != 2 {
		t.Fatalf("replies = %+v, want 2", sc.Replies)
	}
	if sc.Replies[0].WebID != "wr-1" || sc.Replies[0].ExternalID != "r1" {
		t.Errorf("web reply = %+v, want web_id wr-1 and external_id r1", sc.Replies[0])
	}
	if sc.Replies[1].WebID != "" || sc.Replies[1].ExternalID != "r2" {
		t.Errorf("local reply = %+v, want no web_id and external_id r2", sc.Replies[1])
	}
}

// Both payload builders, the CLI upsert and the browser relay, read comments
// through the same loader. Pulled comments carry web_id; local ones leave the
// key out so old crit-web sees the same JSON as before.
func TestShareLoaders_SendWebIDOnlyForPulledComments(t *testing.T) {
	dir := t.TempDir()
	writeCritJSONForTest(t, dir, CritJSON{
		ReviewRound: 1,
		Files: map[string]CritJSONFile{"plan.md": {Comments: []Comment{
			{ID: "c1", StartLine: 1, EndLine: 1, Body: "local", ReviewRound: 1},
			{ID: "web-1", StartLine: 2, EndLine: 2, Body: "pulled", ReviewRound: 1, WebID: "wc-1",
				Replies: []session.Reply{{ID: "r1", Body: "pulled reply", WebID: "wr-1"}}},
		}}},
	})
	critPath := filepath.Join(dir, ".crit")

	relay, _ := LoadCommentsForShare(critPath, []string{"plan.md"}, "")
	files := []ShareFile{{Path: "plan.md", Content: "a\nb\n"}}
	upsert, _ := LoadShareComments(critPath, files, []string{"plan.md"}, []string{"plan.md"}, "", "")

	for name, comments := range map[string][]ShareComment{"relay": relay, "upsert": upsert} {
		data, err := json.Marshal(comments)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		got := string(data)
		for _, want := range []string{`"external_id":"web-1"`, `"web_id":"wc-1"`, `"web_id":"wr-1"`, `"external_id":"c1"`} {
			if !strings.Contains(got, want) {
				t.Errorf("%s payload lacks %s: %s", name, want, got)
			}
		}
		if n := strings.Count(got, `"web_id"`); n != 2 {
			t.Errorf("%s payload has %d web_id keys, want 2: %s", name, n, got)
		}
	}
}

// A pull that adds a reply to an existing comment stores the reply's web id
// in the review file.
func TestMergeWebComments_ReplyUpdateStoresWebID(t *testing.T) {
	dir := t.TempDir()
	critPath := filepath.Join(dir, ".crit")
	cj := CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{
		"main.go": {Comments: []Comment{{ID: "c1", Body: "look here", StartLine: 1, EndLine: 1}}},
	}}
	data, _ := json.Marshal(cj)
	if err := os.WriteFile(session.MustMkdirAll(review.ReviewPathsFor(critPath).Review), data, 0o644); err != nil {
		t.Fatalf("write review file: %v", err)
	}
	if err := MergeWebComments(critPath, nil, map[string][]WebReply{"c1": {{ID: "wr-9", Body: "ok"}}}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	raw, err := os.ReadFile(review.ReviewPathsFor(critPath).Review)
	if err != nil {
		t.Fatalf("read review file: %v", err)
	}
	var got CritJSON
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	replies := got.Files["main.go"].Comments[0].Replies
	if len(replies) != 1 || replies[0].WebID != "wr-9" {
		t.Errorf("replies = %+v, want web_id wr-9", replies)
	}
}

// After a re-share that sent web_id, crit-web keeps its row with no
// external_id. The next pull must still see it as the comment it already
// has, even when the local file path differs from crit-web's (a preview
// outside cwd), and merge new replies into it.
func TestDedupWebComments_MatchesByWebID(t *testing.T) {
	cj := session.CritJSON{Files: map[string]session.CritJSONFile{
		"../site/page.html": {Comments: []session.Comment{
			{ID: "web-2", Body: "web reviewer comment", StartLine: 1, EndLine: 1, WebID: "wc-1"},
		}},
	}}
	incoming := []WebComment{
		{ID: "wc-1", Body: "web reviewer comment", FilePath: "page.html", StartLine: 1, EndLine: 1,
			Replies: []WebReply{{ID: "wr-1", Body: "new reply"}}},
		{ID: "wc-2", Body: "another comment", FilePath: "page.html", StartLine: 2, EndLine: 2},
	}
	fresh, updates := DedupWebComments(cj, incoming)
	if len(fresh) != 1 || fresh[0].ID != "wc-2" {
		t.Errorf("new comments = %+v, want only wc-2", fresh)
	}
	if got := updates["web-2"]; len(got) != 1 || got[0].ID != "wr-1" {
		t.Errorf("reply updates = %+v, want wr-1 under web-2", updates)
	}
}
