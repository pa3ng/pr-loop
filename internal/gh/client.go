package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Client is everything the loop needs from GitHub.
type Client interface {
	Snapshot(ctx context.Context, q SnapshotQuery) ([]PR, error)
	Comment(ctx context.Context, prURL, body string) error
	RerunFailed(ctx context.Context, repo string, runID int64) error
	UpdateBranch(ctx context.Context, prURL string) error
	EnableAutoMerge(ctx context.Context, prURL, method string) error
	// PRState returns OPEN, CLOSED or MERGED.
	PRState(ctx context.Context, prURL string) (string, error)
}

// SnapshotQuery scopes the snapshot.
type SnapshotQuery struct {
	Me   string   // the captain's login
	Orgs []string // limit to these orgs; empty means everywhere
	Bots []string // extra logins to treat as bots
	// ReviewBotAuthors are bot logins whose PRs count as human-authored, so
	// they are reviewed. Applies to the PR author only, never to reviewers.
	ReviewBotAuthors []string
	// ReviewedSince bounds the "already reviewed by me" search, which
	// otherwise returns every long-lived PR the captain ever reviewed.
	ReviewedSince time.Time
}

// CLI implements Client with the gh command. The zero value runs the real gh.
type CLI struct {
	// Exec runs gh with args; nil runs the gh binary (tests inject a fake).
	Exec func(ctx context.Context, args ...string) ([]byte, error)
	// Sleep waits between retries; nil waits on a timer that honors ctx.
	Sleep func(ctx context.Context, d time.Duration) error
}

// retryDelays are the waits before the second and third attempt of a call
// that failed for a reason worth retrying.
var retryDelays = []time.Duration{time.Second, 3 * time.Second}

// run calls gh, retrying transient failures. Use it only for calls that are
// safe to repeat.
func (c CLI) run(ctx context.Context, args ...string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		out, err := c.runOnce(ctx, args...)
		if err == nil || attempt >= len(retryDelays) || ctx.Err() != nil || !Transient(err) {
			return out, err
		}
		log.Printf("retrying in %s after: %v", retryDelays[attempt], err)
		if err := c.sleep(ctx, retryDelays[attempt]); err != nil {
			return nil, fmt.Errorf("waiting to retry: %w", err)
		}
	}
}

func (c CLI) runOnce(ctx context.Context, args ...string) ([]byte, error) {
	if c.Exec != nil {
		return c.Exec(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gh %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (c CLI) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var httpStatus = regexp.MustCompile(`HTTP (\d{3})`)

// Transient reports whether a gh failure is worth retrying: a network error,
// a GitHub 5xx or timeout, or a rate limit. Auth and validation errors (other
// 4xx) are not; repeating them cannot help.
func Transient(err error) bool {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "secondary rate limit") || strings.Contains(msg, "abuse detection") {
		return true
	}
	if m := httpStatus.FindStringSubmatch(err.Error()); m != nil {
		return m[1][0] == '5' || m[1] == "429"
	}
	for _, s := range []string{
		"read tcp", "write tcp", "dial tcp", "connection reset", "connection refused", "broken pipe",
		"i/o timeout", "tls handshake timeout", "timeout awaiting", "unexpected eof", "no such host",
		"bad gateway", "gateway timeout", "service unavailable",
		"something went wrong while executing your query", // GraphQL's timeout message
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// Comment posts a PR conversation comment.
func (c CLI) Comment(ctx context.Context, prURL, body string) error {
	// Not retried: a comment that timed out may still have posted.
	if _, err := c.runOnce(ctx, "pr", "comment", prURL, "--body", body); err != nil {
		return fmt.Errorf("commenting on %s: %w", prURL, err)
	}
	return nil
}

// RerunFailed re-runs the failed jobs of one Actions run.
func (c CLI) RerunFailed(ctx context.Context, repo string, runID int64) error {
	if _, err := c.run(ctx, "run", "rerun", fmt.Sprint(runID), "--failed", "-R", repo); err != nil {
		return fmt.Errorf("re-running run %d in %s: %w", runID, repo, err)
	}
	return nil
}

// UpdateBranch merges the base branch into the PR branch on GitHub.
func (c CLI) UpdateBranch(ctx context.Context, prURL string) error {
	if _, err := c.run(ctx, "pr", "update-branch", prURL); err != nil {
		return fmt.Errorf("updating branch of %s: %w", prURL, err)
	}
	return nil
}

// EnableAutoMerge asks GitHub to merge the PR once its requirements pass.
func (c CLI) EnableAutoMerge(ctx context.Context, prURL, method string) error {
	if _, err := c.run(ctx, "pr", "merge", prURL, "--auto", "--"+method); err != nil {
		return fmt.Errorf("enabling auto-merge on %s: %w", prURL, err)
	}
	return nil
}

// PRState returns the PR's state: OPEN, CLOSED or MERGED.
func (c CLI) PRState(ctx context.Context, prURL string) (string, error) {
	out, err := c.run(ctx, "pr", "view", prURL, "--json", "state", "--jq", ".state")
	if err != nil {
		return "", fmt.Errorf("reading state of %s: %w", prURL, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Snapshot returns every open PR the captain authored, plus every open PR
// where the captain is personally requested as a reviewer (team requests do
// not count) or reviewed recently (a new push makes that review stale).
func (c CLI) Snapshot(ctx context.Context, q SnapshotQuery) ([]PR, error) {
	scope := " is:pr is:open archived:false"
	for _, org := range q.Orgs {
		scope += " org:" + org
	}
	authored, err := c.search(ctx, "author:@me"+scope, q)
	if err != nil {
		return nil, fmt.Errorf("listing authored PRs: %w", err)
	}
	requested, err := c.search(ctx, "user-review-requested:@me"+scope, q)
	if err != nil {
		return nil, fmt.Errorf("listing review-requested PRs: %w", err)
	}
	reviewed, err := c.search(ctx, "reviewed-by:@me -author:@me updated:>="+q.ReviewedSince.Format("2006-01-02")+scope, q)
	if err != nil {
		return nil, fmt.Errorf("listing reviewed PRs: %w", err)
	}

	byURL := map[string]PR{}
	for _, pr := range authored {
		pr.Role = RoleAuthor
		byURL[pr.URL] = pr
	}
	for _, pr := range append(requested, reviewed...) {
		if _, isMine := byURL[pr.URL]; isMine || strings.EqualFold(pr.Author, q.Me) {
			continue
		}
		pr.Role = RoleReviewer
		byURL[pr.URL] = pr
	}
	prs := make([]PR, 0, len(byURL))
	for _, pr := range byURL {
		prs = append(prs, pr)
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].URL < prs[j].URL })
	return prs, nil
}

func (c CLI) search(ctx context.Context, search string, q SnapshotQuery) ([]PR, error) {
	var prs []PR
	cursor := ""
	for {
		args := []string{"api", "graphql", "-f", "query=" + snapshotQuery, "-f", "q=" + search}
		if cursor != "" {
			args = append(args, "-f", "cursor="+cursor)
		}
		out, err := c.run(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("searching %q: %w", search, err)
		}
		var resp searchResponse
		if err := json.Unmarshal(out, &resp); err != nil {
			return nil, fmt.Errorf("decoding search %q: %w", search, err)
		}
		if len(resp.Errors) > 0 {
			return nil, fmt.Errorf("search %q: %s", search, resp.Errors[0].Message)
		}
		for _, node := range resp.Data.Search.Nodes {
			if node.URL == "" {
				continue // not a pull request
			}
			prs = append(prs, node.toPR(q))
		}
		if !resp.Data.Search.PageInfo.HasNextPage {
			return prs, nil
		}
		cursor = resp.Data.Search.PageInfo.EndCursor
	}
}

const snapshotQuery = `query($q: String!, $cursor: String) {
  search(query: $q, type: ISSUE, first: 10, after: $cursor) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest {
      number url title isDraft createdAt body
      author { login __typename }
      headRefName headRefOid baseRefName mergeable mergeStateStatus reviewDecision
      repository { nameWithOwner squashMergeAllowed mergeCommitAllowed rebaseMergeAllowed }
      commits(last: 1) { nodes { commit { committedDate statusCheckRollup { contexts(first: 100) { nodes {
        __typename
        ... on CheckRun { name status conclusion detailsUrl checkSuite { workflowRun { databaseId } } }
        ... on StatusContext { context state targetUrl }
      } } } } } }
      reviewRequests(first: 20) { nodes { requestedReviewer {
        __typename
        ... on User { login }
        ... on Bot { login }
        ... on Mannequin { login }
        ... on Team { slug organization { login } }
      } } }
      latestReviews(first: 50) { nodes { author { login __typename } state submittedAt commit { oid } } }
      reviewThreads(first: 100) { nodes { id isResolved comments(last: 1) { nodes { id url createdAt author { login } } } } }
      ready: timelineItems(last: 1, itemTypes: [READY_FOR_REVIEW_EVENT]) { nodes { ... on ReadyForReviewEvent { createdAt } } }
      forcePush: timelineItems(last: 1, itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT]) { nodes { ... on HeadRefForcePushedEvent { createdAt } } }
    } }
  }
}`

type actor struct {
	Login    string `json:"login"`
	Typename string `json:"__typename"`
}

type searchResponse struct {
	Data struct {
		Search struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []prNode `json:"nodes"`
		} `json:"search"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type prNode struct {
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	Title          string    `json:"title"`
	IsDraft        bool      `json:"isDraft"`
	CreatedAt      time.Time `json:"createdAt"`
	Body           string    `json:"body"`
	Author         actor     `json:"author"`
	HeadRefName    string    `json:"headRefName"`
	HeadRefOid     string    `json:"headRefOid"`
	BaseRefName    string    `json:"baseRefName"`
	Mergeable      string    `json:"mergeable"`
	MergeState     string    `json:"mergeStateStatus"`
	ReviewDecision string    `json:"reviewDecision"`
	Repository     struct {
		NameWithOwner      string `json:"nameWithOwner"`
		SquashMergeAllowed bool   `json:"squashMergeAllowed"`
		MergeCommitAllowed bool   `json:"mergeCommitAllowed"`
		RebaseMergeAllowed bool   `json:"rebaseMergeAllowed"`
	} `json:"repository"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				CommittedDate     time.Time `json:"committedDate"`
				StatusCheckRollup *struct {
					Contexts struct {
						Nodes []contextNode `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer struct {
				Typename     string `json:"__typename"`
				Login        string `json:"login"`
				Slug         string `json:"slug"`
				Organization struct {
					Login string `json:"login"`
				} `json:"organization"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	LatestReviews struct {
		Nodes []struct {
			Author      actor     `json:"author"`
			State       string    `json:"state"`
			SubmittedAt time.Time `json:"submittedAt"`
			Commit      struct {
				Oid string `json:"oid"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"latestReviews"`
	ReviewThreads struct {
		Nodes []struct {
			ID         string `json:"id"`
			IsResolved bool   `json:"isResolved"`
			Comments   struct {
				Nodes []struct {
					ID        string    `json:"id"`
					URL       string    `json:"url"`
					CreatedAt time.Time `json:"createdAt"`
					Author    actor     `json:"author"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Ready struct {
		Nodes []struct {
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"ready"`
	ForcePush struct {
		Nodes []struct {
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"forcePush"`
}

// contextNode is a CheckRun or a StatusContext from statusCheckRollup.
type contextNode struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"detailsUrl"`
	CheckSuite *struct {
		WorkflowRun *struct {
			DatabaseID int64 `json:"databaseId"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"targetUrl"`
}

func (n prNode) toPR(q SnapshotQuery) PR {
	isBot := func(a actor) bool { return IsBot(a.Login, a.Typename, q.Bots) }
	pr := PR{
		Repo:           n.Repository.NameWithOwner,
		Number:         n.Number,
		URL:            n.URL,
		Title:          n.Title,
		Author:         n.Author.Login,
		AuthorBot:      isBot(n.Author) && !SameLogin(n.Author.Login, q.ReviewBotAuthors),
		IsDraft:        n.IsDraft,
		CreatedAt:      n.CreatedAt,
		ReadyAt:        n.CreatedAt,
		HeadSHA:        n.HeadRefOid,
		HeadRef:        n.HeadRefName,
		BaseRef:        n.BaseRefName,
		Mergeable:      n.Mergeable,
		MergeState:     n.MergeState,
		ReviewDecision: n.ReviewDecision,
		Body:           n.Body,
	}
	if len(n.Ready.Nodes) > 0 {
		pr.ReadyAt = n.Ready.Nodes[0].CreatedAt
	}
	if len(n.Commits.Nodes) > 0 {
		head := n.Commits.Nodes[0].Commit
		pr.LastPushAt = head.CommittedDate
		if head.StatusCheckRollup != nil {
			for _, c := range head.StatusCheckRollup.Contexts.Nodes {
				pr.Checks = append(pr.Checks, c.toCheck())
			}
		}
	}
	if len(n.ForcePush.Nodes) > 0 && n.ForcePush.Nodes[0].CreatedAt.After(pr.LastPushAt) {
		pr.LastPushAt = n.ForcePush.Nodes[0].CreatedAt
	}
	if n.Repository.SquashMergeAllowed {
		pr.MergeMethods = append(pr.MergeMethods, "squash")
	}
	if n.Repository.MergeCommitAllowed {
		pr.MergeMethods = append(pr.MergeMethods, "merge")
	}
	if n.Repository.RebaseMergeAllowed {
		pr.MergeMethods = append(pr.MergeMethods, "rebase")
	}
	for _, r := range n.ReviewRequests.Nodes {
		rr := r.RequestedReviewer
		switch rr.Typename {
		case "Team":
			pr.RequestedReviewers = append(pr.RequestedReviewers, Reviewer{Login: rr.Organization.Login + "/" + rr.Slug, IsTeam: true})
		default:
			pr.RequestedReviewers = append(pr.RequestedReviewers, Reviewer{Login: rr.Login, IsBot: isBot(actor{rr.Login, rr.Typename})})
		}
	}
	for _, r := range n.LatestReviews.Nodes {
		pr.Reviews = append(pr.Reviews, Review{
			Login: r.Author.Login, IsBot: isBot(r.Author), State: r.State,
			SubmittedAt: r.SubmittedAt, CommitSHA: r.Commit.Oid,
		})
	}
	for _, t := range n.ReviewThreads.Nodes {
		th := Thread{ID: t.ID, IsResolved: t.IsResolved}
		if len(t.Comments.Nodes) > 0 {
			last := t.Comments.Nodes[0]
			th.LastCommentID, th.LastAuthor, th.LastAt, th.URL = last.ID, last.Author.Login, last.CreatedAt, last.URL
		}
		pr.Threads = append(pr.Threads, th)
	}
	return pr
}

func (c contextNode) toCheck() Check {
	if c.Typename == "StatusContext" {
		check := Check{Name: c.Context, URL: c.TargetURL, State: CheckPending}
		switch c.State {
		case "SUCCESS":
			check.State = CheckPass
		case "FAILURE", "ERROR":
			check.State = CheckFail
		}
		return check
	}
	check := Check{Name: c.Name, URL: c.DetailsURL, State: CheckPending}
	if c.CheckSuite != nil && c.CheckSuite.WorkflowRun != nil {
		check.RunID = c.CheckSuite.WorkflowRun.DatabaseID
	}
	if c.Status == "COMPLETED" {
		switch c.Conclusion {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			check.State = CheckPass
		default:
			check.State = CheckFail
		}
	}
	return check
}

// IsBot reports whether a login belongs to a bot: GitHub says so, the login
// carries the [bot] suffix, or the config lists it.
func IsBot(login, typename string, extra []string) bool {
	if typename == "Bot" || strings.HasSuffix(login, "[bot]") {
		return true
	}
	for _, b := range extra {
		if strings.EqualFold(b, login) {
			return true
		}
	}
	return false
}

// SameLogin reports whether login is in logins, ignoring case and a leading
// "app/" on either side (gh shows app logins as app/<name>).
func SameLogin(login string, logins []string) bool {
	login = strings.TrimPrefix(strings.ToLower(login), "app/")
	for _, l := range logins {
		if strings.TrimPrefix(strings.ToLower(l), "app/") == login {
			return true
		}
	}
	return false
}
