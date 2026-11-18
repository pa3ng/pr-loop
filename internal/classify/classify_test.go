package classify

import (
	"strings"
	"testing"

	"github.com/pa3ng/pr-loop/internal/gh"
)

func TestClassify(t *testing.T) {
	rules := Rules{Me: "pa3ng", IgnoredCheck: func(name string) bool { return strings.HasPrefix(name, "Lint") }}
	green := func(mut func(*gh.PR)) gh.PR {
		pr := gh.PR{Role: gh.RoleAuthor, Mergeable: "MERGEABLE", Checks: []gh.Check{{Name: "test", State: gh.CheckPass}}}
		mut(&pr)
		return pr
	}
	failing := gh.Check{Name: "test", State: gh.CheckFail}
	theirThread := gh.Thread{LastAuthor: "gemini-code-assist", LastCommentID: "c1"}

	tests := []struct {
		name string
		pr   gh.PR
		want State
	}{
		{"conflict beats red CI", green(func(p *gh.PR) { p.Mergeable = "CONFLICTING"; p.Checks = []gh.Check{failing} }), StateConflict},
		{"red CI", green(func(p *gh.PR) { p.Checks = []gh.Check{failing} }), StateCIRed},
		{"ignored check failing is not red", green(func(p *gh.PR) { p.Checks = []gh.Check{{Name: "Linting", State: gh.CheckFail}} }), StateAwaitingReview},
		{"red CI beats open threads", green(func(p *gh.PR) { p.Checks = []gh.Check{failing}; p.Threads = []gh.Thread{theirThread} }), StateCIRed},
		{"open thread needs replies", green(func(p *gh.PR) { p.Threads = []gh.Thread{theirThread} }), StateNeedsReplies},
		{"thread where I spoke last is not open", green(func(p *gh.PR) { p.Threads = []gh.Thread{{LastAuthor: "PA3NG"}} }), StateAwaitingReview},
		{"resolved thread is not open", green(func(p *gh.PR) { p.Threads = []gh.Thread{{LastAuthor: "bob", IsResolved: true}} }), StateAwaitingReview},
		{"pending checks", green(func(p *gh.PR) { p.Checks = append(p.Checks, gh.Check{State: gh.CheckPending}) }), StateCIRunning},
		{"green draft", green(func(p *gh.PR) { p.IsDraft = true; p.ReviewDecision = "APPROVED" }), StateDraft},
		{"mergeability not computed", green(func(p *gh.PR) { p.Mergeable = "UNKNOWN" }), StateMergeUnknown},
		{"approved and green", green(func(p *gh.PR) { p.ReviewDecision = "APPROVED" }), StateReadyToMerge},
		{"awaiting review", green(func(p *gh.PR) { p.ReviewDecision = "REVIEW_REQUIRED" }), StateAwaitingReview},
		{"reviewer, personally requested", gh.PR{Role: gh.RoleReviewer, HeadSHA: "h2", RequestedReviewers: []gh.Reviewer{{Login: "pa3ng"}}}, StateReviewOpen},
		{"reviewer, new commits since my review", gh.PR{Role: gh.RoleReviewer, HeadSHA: "h2", Reviews: []gh.Review{{Login: "pa3ng", State: "COMMENTED", CommitSHA: "h1"}}}, StateReviewOpen},
		{"reviewer, new commits since I approved", gh.PR{Role: gh.RoleReviewer, HeadSHA: "h2", Reviews: []gh.Review{{Login: "pa3ng", State: "APPROVED", CommitSHA: "h1"}}}, StateReviewIdle},
		{"reviewer, my review is current", gh.PR{Role: gh.RoleReviewer, HeadSHA: "h2", Reviews: []gh.Review{{Login: "pa3ng", CommitSHA: "h2"}}}, StateReviewIdle},
		{"reviewer, only my team is requested", gh.PR{Role: gh.RoleReviewer, RequestedReviewers: []gh.Reviewer{{Login: "acme/ledger", IsTeam: true}}}, StateReviewIdle},
		{"reviewer, draft", gh.PR{Role: gh.RoleReviewer, IsDraft: true, RequestedReviewers: []gh.Reviewer{{Login: "pa3ng"}}}, StateReviewDraft},
		{"reviewer, bot author", gh.PR{Role: gh.RoleReviewer, AuthorBot: true, RequestedReviewers: []gh.Reviewer{{Login: "pa3ng"}}}, StateReviewBot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.pr, rules).State; got != tt.want {
				t.Fatalf("Classify() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestApprovedWithoutRequiredReviews(t *testing.T) {
	tests := []struct {
		name    string
		reviews []gh.Review
		want    bool
	}{
		{"human approval", []gh.Review{{Login: "bob", State: "APPROVED"}}, true},
		{"bot approval only", []gh.Review{{Login: "moov-review-bot", IsBot: true, State: "APPROVED"}}, false},
		{"approval plus change request", []gh.Review{{Login: "bob", State: "APPROVED"}, {Login: "amy", State: "CHANGES_REQUESTED"}}, false},
		{"no reviews", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Approved(gh.PR{Reviews: tt.reviews}); got != tt.want {
				t.Fatalf("Approved() = %v, want %v", got, tt.want)
			}
		})
	}
}
