// Package classify puts each PR into exactly one state using fixed rules.
// It is a pure function of the snapshot; what to do about a state is the
// policy package's job.
package classify

import (
	"strings"

	"github.com/pa3ng/pr-loop/internal/gh"
)

// State is the single bucket a PR is in.
type State string

const (
	// Captain's own PRs, in precedence order.
	StateConflict       State = "conflict"        // merge conflicts with the base branch
	StateCIRed          State = "ci-red"          // a non-ignored check failed
	StateNeedsReplies   State = "needs-replies"   // unresolved review threads awaiting the author
	StateCIRunning      State = "ci-running"      // checks still pending
	StateDraft          State = "draft"           // green draft; the captain marks it ready
	StateReadyToMerge   State = "ready-to-merge"  // approved, green, mergeable
	StateAwaitingReview State = "awaiting-review" // green, ready, not approved
	StateMergeUnknown   State = "merge-unknown"   // GitHub has not computed mergeability yet

	// Other people's PRs where the captain reviews.
	StateReviewOpen  State = "review-open"  // personally requested, or new commits since the captain's non-approving review
	StateReviewDraft State = "review-draft" // draft; not reviewed until ready
	StateReviewIdle  State = "review-idle"  // nothing new to review
	StateReviewBot   State = "review-bot"   // opened by a bot; left to humans
)

// Rules are the inputs classification needs besides the PR.
type Rules struct {
	Me           string
	IgnoredCheck func(name string) bool
}

// Result is the state plus the evidence behind it.
type Result struct {
	State        State
	FailedChecks []gh.Check
	OpenThreads  []gh.Thread // unresolved, last word not the captain's
	Approved     bool
}

// Classify returns the PR's state.
func Classify(pr gh.PR, rules Rules) Result {
	if pr.Role == gh.RoleReviewer {
		return Result{State: reviewerState(pr, rules.Me)}
	}

	r := Result{Approved: Approved(pr)}
	pending := false
	for _, c := range pr.Checks {
		switch {
		case c.State == gh.CheckFail && !rules.IgnoredCheck(c.Name):
			r.FailedChecks = append(r.FailedChecks, c)
		case c.State == gh.CheckPending:
			pending = true
		}
	}
	for _, t := range pr.Threads {
		if !t.IsResolved && t.LastAuthor != "" && !strings.EqualFold(t.LastAuthor, rules.Me) {
			r.OpenThreads = append(r.OpenThreads, t)
		}
	}

	switch {
	case pr.Mergeable == "CONFLICTING":
		r.State = StateConflict
	case len(r.FailedChecks) > 0:
		r.State = StateCIRed
	case len(r.OpenThreads) > 0:
		r.State = StateNeedsReplies
	case pending:
		r.State = StateCIRunning
	case pr.IsDraft:
		r.State = StateDraft
	case pr.Mergeable != "MERGEABLE":
		r.State = StateMergeUnknown
	case r.Approved:
		r.State = StateReadyToMerge
	default:
		r.State = StateAwaitingReview
	}
	return r
}

func reviewerState(pr gh.PR, me string) State {
	switch {
	case pr.AuthorBot:
		return StateReviewBot
	case pr.IsDraft:
		return StateReviewDraft
	}
	for _, rr := range pr.RequestedReviewers {
		if !rr.IsTeam && strings.EqualFold(rr.Login, me) {
			return StateReviewOpen
		}
	}
	for _, rv := range pr.Reviews {
		// A push after the captain approved does not ask for another review.
		if strings.EqualFold(rv.Login, me) && rv.State != "APPROVED" && rv.CommitSHA != pr.HeadSHA {
			return StateReviewOpen
		}
	}
	return StateReviewIdle
}

// Approved uses GitHub's review decision when branch protection requires
// reviews; otherwise one human approval and no outstanding change request.
func Approved(pr gh.PR) bool {
	if pr.ReviewDecision != "" {
		return pr.ReviewDecision == "APPROVED"
	}
	approved := false
	for _, rv := range pr.Reviews {
		if rv.IsBot {
			continue
		}
		switch rv.State {
		case "APPROVED":
			approved = true
		case "CHANGES_REQUESTED":
			return false
		}
	}
	return approved
}
