package share

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/session"
)

var (
	testLocalResponse = session.Response{
		ID: "resp_1", ReviewRound: 2, State: session.ResponseApproved, Body: "lgtm",
		Author: "me", SubmittedAt: "2026-12-10T10:00:00Z", CommentIDs: []string{"c_1"},
		Origin: session.ResponseOriginLocal,
	}
	testWebResponse = session.Response{
		ID: "resp_w", ExternalID: "uuid-1", State: session.ResponseCommented,
		Origin: session.ResponseOriginWeb,
	}
)

func TestShareResponses_SendsLocalOnly(t *testing.T) {
	got := ShareResponses([]session.Response{testLocalResponse, testWebResponse})
	if len(got) != 1 {
		t.Fatalf("got %d responses, want only the local one", len(got))
	}
	want := ShareResponse{
		ExternalID: "resp_1", ReviewRound: 2, State: "approved", Body: "lgtm",
		Author: "me", SubmittedAt: "2026-12-10T10:00:00Z", CommentExternalIDs: []string{"c_1"},
	}
	if got[0].ExternalID != want.ExternalID || got[0].State != want.State || got[0].ReviewRound != want.ReviewRound ||
		got[0].Body != want.Body || got[0].Author != want.Author || got[0].SubmittedAt != want.SubmittedAt ||
		len(got[0].CommentExternalIDs) != 1 || got[0].CommentExternalIDs[0] != "c_1" {
		t.Errorf("wire response = %+v, want %+v", got[0], want)
	}
}

func TestAddResponses(t *testing.T) {
	tests := []struct {
		name      string
		responses []session.Response
		wantKey   bool
	}{
		{"none", nil, false},
		{"web only", []session.Response{testWebResponse}, false},
		{"local", []session.Response{testLocalResponse}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := BuildUpsertPayload(nil, nil, "tok", 1, nil, "")
			AddResponses(payload, tt.responses)
			if _, ok := payload["responses"]; ok != tt.wantKey {
				t.Errorf("responses key present = %v, want %v", ok, tt.wantKey)
			}
		})
	}
}

func TestComputeShareHash_Responses(t *testing.T) {
	files := []ShareFile{{Path: "a.md", Content: "x"}}
	base := computeShareHash(files, nil, nil)
	if got := computeShareHash(files, nil, []session.Response{testWebResponse}); got != base {
		t.Error("a web response must not change the hash: it is never uploaded")
	}
	withLocal := computeShareHash(files, nil, []session.Response{testLocalResponse})
	if withLocal == base {
		t.Error("a new local response must change the hash so it triggers a re-share")
	}
	second := testLocalResponse
	second.ID = "resp_2"
	if computeShareHash(files, nil, []session.Response{testLocalResponse, second}) == withLocal {
		t.Error("a second local response must change the hash")
	}
}

func TestUpsertShareToWeb_SendsResponses(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		_ = json.NewEncoder(w).Encode(map[string]any{"url": "http://x/r/tok", "review_round": 2, "changed": true})
	}))
	defer srv.Close()

	cfg := session.CritJSON{
		ShareURL:    srv.URL + "/r/tok",
		DeleteToken: "del",
		ReviewRound: 1,
		Responses:   []session.Response{testLocalResponse, testWebResponse},
	}
	files := []ShareFile{{Path: "a.md", Content: "x"}}
	if _, err := upsertShareToWeb(cfg, files, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	list, ok := body["responses"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("responses in PUT body = %v, want one local response", body["responses"])
	}
	if r := list[0].(map[string]any); r["external_id"] != "resp_1" || r["state"] != "approved" {
		t.Errorf("response = %v", r)
	}
}

func TestMergeWebCommentsInto_KeepsAuthorType(t *testing.T) {
	cj := session.CritJSON{Files: map[string]session.CritJSONFile{}}
	mergeWebCommentsInto(&cj, []WebComment{{
		Body: "from the bot", FilePath: "a.md", StartLine: 1, EndLine: 1,
		AuthorDisplayName: "ci[bot]", AuthorType: "service_account",
		Replies: []WebReply{{Body: "reply", AuthorDisplayName: "ci[bot]", AuthorType: "service_account"}},
	}}, nil, nil)
	comments := cj.Files["a.md"].Comments
	if len(comments) != 1 || comments[0].AuthorType != "service_account" {
		t.Fatalf("comments = %+v, want author_type kept", comments)
	}
	if len(comments[0].Replies) != 1 || comments[0].Replies[0].AuthorType != "service_account" {
		t.Errorf("replies = %+v, want author_type kept", comments[0].Replies)
	}
}
