// Package gh reads open pull requests from GitHub and performs the few writes
// the loop makes (nudge comments, CI re-runs, merges). It shells out to the gh
// CLI so it reuses the captain's existing GitHub auth.
package gh

import "time"

// Role says why a PR is in the snapshot.
type Role string

const (
	// RoleAuthor is a PR the captain opened.
	RoleAuthor Role = "author"
	// RoleReviewer is someone else's PR where the captain is a requested reviewer.
	RoleReviewer Role = "reviewer"
)

// CheckState is a CI check's outcome, collapsed to what the loop acts on.
type CheckState string

const (
	CheckPass    CheckState = "pass"
	CheckFail    CheckState = "fail"
	CheckPending CheckState = "pending"
)

// PR is one open pull request as the loop sees it.
type PR struct {
	Role       Role
	Repo       string // owner/name
	Number     int
	URL        string
	Title      string
	Author     string
	AuthorBot  bool
	IsDraft    bool
	CreatedAt  time.Time
	ReadyAt    time.Time // last time it left draft, or CreatedAt
	LastPushAt time.Time // last time the head branch moved
	HeadSHA    string
	HeadRef    string
	BaseRef    string
	// Mergeable is GitHub's MERGEABLE, CONFLICTING or UNKNOWN.
	Mergeable string
	// MergeState is GitHub's mergeStateStatus: BEHIND, BLOCKED, CLEAN, DIRTY, ...
	MergeState string
	// ReviewDecision is APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED or empty
	// when the base branch requires no review.
	ReviewDecision     string
	Body               string
	Checks             []Check
	Reviews            []Review // latest review per reviewer
	RequestedReviewers []Reviewer
	Threads            []Thread
	MergeMethods       []string // allowed by the repo, in preference order
}

// Check is one CI check on the head commit.
type Check struct {
	Name  string
	State CheckState
	URL   string
	RunID int64 // GitHub Actions run ID, 0 when the check is not an Actions run
}

// Review is a reviewer's latest review.
type Review struct {
	Login       string
	IsBot       bool
	State       string // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED
	SubmittedAt time.Time
	CommitSHA   string
}

// Reviewer is a pending review request.
type Reviewer struct {
	Login  string // user login, or org/team-slug for a team
	IsBot  bool
	IsTeam bool
}

// Thread is a review thread, reduced to its last comment.
type Thread struct {
	ID            string
	IsResolved    bool
	LastCommentID string
	LastAuthor    string
	LastAt        time.Time
	URL           string
}
