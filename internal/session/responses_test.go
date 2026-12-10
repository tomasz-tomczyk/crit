package session

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func responseIDs(rs []Response) []string {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	return ids
}

func TestMergeResponseLists(t *testing.T) {
	local := Response{ID: "resp_a", State: ResponseApproved, Origin: ResponseOriginLocal}
	web := Response{ID: "resp_w", ExternalID: "uuid-1", State: ResponseCommented, Origin: ResponseOriginWeb}
	tests := []struct {
		name      string
		base      []Response
		extra     []Response
		wantIDs   []string
		wantAdded bool
	}{
		{"nothing to add", []Response{local}, nil, []string{"resp_a"}, false},
		{"into empty", nil, []Response{local}, []string{"resp_a"}, true},
		{"same id skipped", []Response{local}, []Response{local}, []string{"resp_a"}, false},
		{"new appended in order", []Response{local}, []Response{web}, []string{"resp_a", "resp_w"}, true},
		{"same external id skipped", []Response{web}, []Response{{ID: "resp_other", ExternalID: "uuid-1"}}, []string{"resp_w"}, false},
		// crit-web echoes a local response back with external_id = local id.
		{"echo of a local response skipped", []Response{local}, []Response{{ID: "uuid-9", ExternalID: "resp_a"}}, []string{"resp_a"}, false},
		{"duplicates within extra collapse", nil, []Response{web, web}, []string{"resp_w"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, added := mergeResponseLists(tt.base, tt.extra)
			if !slices.Equal(responseIDs(got), tt.wantIDs) {
				t.Errorf("ids = %v, want %v", responseIDs(got), tt.wantIDs)
			}
			if added != tt.wantAdded {
				t.Errorf("added = %v, want %v", added, tt.wantAdded)
			}
		})
	}
}

func TestMergeResponsesInto_Idempotent(t *testing.T) {
	cj := CritJSON{}
	in := []Response{{ID: "x", ExternalID: "uuid-1", State: ResponseApproved, Origin: ResponseOriginWeb}}
	if !MergeResponsesInto(&cj, in) {
		t.Fatal("first merge added nothing")
	}
	if MergeResponsesInto(&cj, in) {
		t.Error("second merge of the same list added again")
	}
	if len(cj.Responses) != 1 {
		t.Errorf("responses = %d, want 1", len(cj.Responses))
	}
}

func TestValidAndInferredResponseState(t *testing.T) {
	for _, s := range []string{ResponseCommented, ResponseApproved, ResponseChangesRequested} {
		if !ValidResponseState(s) {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range []string{"", "approve", "APPROVED", "comment"} {
		if ValidResponseState(s) {
			t.Errorf("%q should be invalid", s)
		}
	}
	if got := InferResponseState(0); got != ResponseApproved {
		t.Errorf("InferResponseState(0) = %q", got)
	}
	if got := InferResponseState(2); got != ResponseCommented {
		t.Errorf("InferResponseState(2) = %q", got)
	}
}

func TestCritJSON_OldFileLoadsWithoutResponses(t *testing.T) {
	var cj CritJSON
	if err := json.Unmarshal([]byte(`{"branch":"main","review_round":1,"files":{}}`), &cj); err != nil {
		t.Fatal(err)
	}
	if len(cj.Responses) != 0 {
		t.Errorf("responses = %v, want none", cj.Responses)
	}
	data, err := json.Marshal(cj)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(data, &raw)
	if _, ok := raw["responses"]; ok {
		t.Error("an empty responses list must not be written, so old readers see the file unchanged")
	}
}

// A response a terminal pull wrote must survive the daemon's next write, even
// though the daemon's memory does not have it.
func TestBuildCritJSON_KeepsDiskResponses(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	disk := Response{ID: "resp_disk", ExternalID: "uuid-1", State: ResponseCommented, Origin: ResponseOriginWeb}
	critPath := seedReview(t, "bbbbbbbbbbbb", CritJSON{Responses: []Response{disk}})

	mem := Response{ID: "resp_mem", State: ResponseApproved, Origin: ResponseOriginLocal}
	cj, _ := buildCritJSON(writeFilesSnapshot{critPath: critPath, responses: []Response{mem}})
	if !slices.Equal(responseIDs(cj.Responses), []string{"resp_mem", "resp_disk"}) {
		t.Errorf("responses = %v, want memory then disk", responseIDs(cj.Responses))
	}
}

func TestSession_LocalResponsesAndCommentIDs(t *testing.T) {
	s := newTestSession(t)
	s.ReviewRound = 2
	mine, _ := s.AddComment("plan.md", 1, 1, "", "mine", "", "me", "")
	other, _ := s.AddComment("plan.md", 3, 3, "", "agent note", "", "agent", "")
	unnamed, _ := s.AddComment("main.go", 1, 1, "", "no author", "", "", "")

	// A comment carried in from round 1 is not part of this round's response.
	s.mu.Lock()
	s.Files[0].Comments = append(s.Files[0].Comments, Comment{ID: "c_old", ReviewRound: 2, CarriedForward: true})
	s.mu.Unlock()

	ids := s.CommentIDsForRound(2, "me")
	if !slices.Contains(ids, mine.ID) || !slices.Contains(ids, unnamed.ID) {
		t.Errorf("ids = %v, want the reviewer's and unnamed comments", ids)
	}
	if slices.Contains(ids, other.ID) || slices.Contains(ids, "c_old") {
		t.Errorf("ids = %v, must not include another author's or carried comments", ids)
	}

	r := s.AddLocalResponse(ResponseApproved, "lgtm", "me", "u1", ids)
	if r.ReviewRound != 2 || r.Origin != ResponseOriginLocal || r.ID == "" {
		t.Errorf("response = %+v", r)
	}
	got := s.Responses()
	if len(got) != 1 || got[0].ID != r.ID {
		t.Fatalf("Responses() = %+v", got)
	}
	got[0].State = "mutated"
	if s.Responses()[0].State != ResponseApproved {
		t.Error("Responses() must return a copy")
	}

	if s.MergeResponses([]Response{{ID: "w1", ExternalID: r.ID}}) {
		t.Error("an echo of the local response must not be added")
	}
	if !s.MergeResponses([]Response{{ID: "w2", ExternalID: "uuid-2", Origin: ResponseOriginWeb}}) {
		t.Error("a new web response must be added")
	}
	if n := len(s.Responses()); n != 2 {
		t.Errorf("responses = %d, want 2", n)
	}
}
