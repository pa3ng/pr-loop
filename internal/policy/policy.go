// Package policy picks at most one next action for a classified PR. It reads
// the ledger but never writes it, so every rule is testable as a pure function.
package policy

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pa3ng/pr-loop/internal/classify"
	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
	"github.com/pa3ng/pr-loop/internal/trace"
)

// Kind is the type of action.
type Kind string

const (
	None    Kind = ""
	Rerun   Kind = "rerun"   // re-run failed Actions jobs
	Request Kind = "request" // hand work to firstmate
	Nudge   Kind = "nudge"   // comment tagging reviewers
	Ask     Kind = "ask"     // numbered question on the desk
)

// Nudge template families.
const (
	FirstLook = "first-look"
	LookAgain = "look-again"
)

// Decision is the one thing to do for a PR now.
type Decision struct {
	Kind Kind
	// Key goes in the ledger once the action succeeds, so it never repeats.
	Key string
	// Status is a short line for the desk: what the PR is waiting on.
	Status string

	RunIDs []int64

	Request *ledger.Request

	NudgeFamily string
	NudgeWho    []string

	Question *ledger.Question
}

// Input is everything Decide looks at.
type Input struct {
	PR     gh.PR
	Result classify.Result
	Footer trace.Footer
	Store  *ledger.Store
	Config config.Config
	Now    time.Time
}

// Decide returns the PR's next action.
func Decide(in Input) Decision {
	pr, res := in.PR, in.Result
	switch res.State {
	case classify.StateConflict:
		return fix(in, "rebase", pr.HeadSHA, rebaseBrief(pr))
	case classify.StateCIRed:
		if in.Config.Fixes.RerunBeforeFix {
			if d, ok := rerun(in); ok {
				return d
			}
		}
		return fix(in, "fix-ci", pr.HeadSHA, ciBrief(pr, res.FailedChecks))
	case classify.StateNeedsReplies:
		return fix(in, "replies", threadsFingerprint(res.OpenThreads), repliesBrief(pr, res.OpenThreads))
	case classify.StateReadyToMerge:
		return mergeQuestion(in)
	case classify.StateAwaitingReview:
		return nudge(in)
	case classify.StateReviewOpen:
		return review(in)
	case classify.StateCIRunning:
		return Decision{Status: "CI running"}
	case classify.StateDraft:
		return Decision{Status: "draft, green; mark it ready when you want reviews"}
	case classify.StateMergeUnknown:
		return Decision{Status: "GitHub is still computing mergeability"}
	case classify.StateReviewDraft:
		return Decision{Status: "draft; review waits until it is ready"}
	case classify.StateReviewIdle:
		return Decision{Status: "nothing new since your last review"}
	case classify.StateReviewBot:
		return Decision{Status: "opened by a bot; not reviewed by the agent"}
	}
	return Decision{Status: "no rule for state " + string(res.State)}
}

func rerun(in Input) (Decision, bool) {
	key := ledger.Key(in.PR.URL, "rerun", in.PR.HeadSHA)
	if in.Store.Done(key) {
		return Decision{}, false
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, c := range in.Result.FailedChecks {
		if c.RunID != 0 && !seen[c.RunID] {
			seen[c.RunID] = true
			ids = append(ids, c.RunID)
		}
	}
	if len(ids) == 0 {
		return Decision{}, false
	}
	return Decision{Kind: Rerun, Key: key, RunIDs: ids, Status: "re-run failed CI jobs once before sending a fix"}, true
}

func fix(in Input, kind, fingerprint, brief string) Decision {
	pr := in.PR
	mem := in.Store.PRs[pr.URL]
	if mem == nil {
		mem = &ledger.PRMemory{}
	}
	if !in.Config.Fixes.Enabled {
		return Decision{Status: kind + " needed; automatic fixes are off"}
	}
	if mem.MuteFixes {
		return Decision{Status: kind + " needed; you stopped automatic fixes on this PR"}
	}
	if in.Config.Fixes.RequireTrace && in.Footer.Session == "" {
		return Decision{Status: kind + " needed; no agent-trace session, so not routed"}
	}
	if r := in.Store.InFlightRequest(pr.URL, pr.HeadSHA, in.Now); r != nil {
		return Decision{Status: fmt.Sprintf("waiting on request %s (%s)", r.ID, r.Kind)}
	}
	key := ledger.Key(pr.URL, kind, fingerprint)
	if in.Store.Done(key) {
		return Decision{Status: kind + " request already sent for this state"}
	}
	if mem.FixesSent >= in.Config.Fixes.MaxPerPR+mem.ExtraFixes {
		return ask(in, "fix-cap", pr.HeadSHA,
			fmt.Sprintf("%s needs %s, and the loop already sent %d fix requests.", ref(pr), kind, mem.FixesSent),
			[]string{"send one more fix request", "stop automatic fixes on this PR"})
	}
	return Decision{
		Kind: Request, Key: key, Status: "send " + kind + " request to firstmate",
		Request: &ledger.Request{
			Kind: kind, PRURL: pr.URL, Repo: pr.Repo, Head: pr.HeadSHA, Branch: pr.HeadRef,
			Session: in.Footer.Session, Task: in.Footer.Task, Risk: string(in.Footer.Risk),
			Brief: brief, CreatedAt: in.Now,
		},
	}
}

func mergeQuestion(in Input) Decision {
	pr := in.PR
	if mem := in.Store.PRs[pr.URL]; mem != nil {
		if mem.HeldHead == pr.HeadSHA {
			return Decision{Status: "approved and green; you said hold"}
		}
		if mem.MergeQueued == pr.HeadSHA {
			return Decision{Status: "auto-merge enabled; GitHub merges when requirements pass"}
		}
	}
	risk := "not graded (no agent-trace footer)"
	if in.Footer.Risk != trace.RiskUnknown {
		risk = string(in.Footer.Risk)
		if in.Footer.RiskReason != "" {
			risk += " - " + in.Footer.RiskReason
		}
	}
	return ask(in, "merge", pr.HeadSHA,
		fmt.Sprintf("%s is approved and green. Risk: %s.", ref(pr), risk),
		[]string{"merge", "hold"})
}

func ask(in Input, kind, fingerprint, text string, options []string) Decision {
	if q := in.Store.PendingQuestion(in.PR.URL, kind); q != nil {
		return Decision{Status: fmt.Sprintf("waiting on desk question %d", q.Number)}
	}
	key := ledger.Key(in.PR.URL, "ask-"+kind, fingerprint)
	if in.Store.Done(key) {
		return Decision{Status: "you answered desk question for this state"}
	}
	return Decision{
		Kind: Ask, Key: key, Status: "ask you on the desk",
		Question: &ledger.Question{Kind: kind, PRURL: in.PR.URL, Head: in.PR.HeadSHA, Branch: in.PR.HeadRef, Text: text, Options: options, AskedAt: in.Now},
	}
}

func review(in Input) Decision {
	pr := in.PR
	if !in.Config.Reviews.Enabled {
		return Decision{Status: "review requested; reviewer agent is off"}
	}
	if slices.ContainsFunc(in.Config.Reviews.SkipRepos, func(repo string) bool { return strings.EqualFold(repo, pr.Repo) }) {
		return Decision{Status: "repo skipped for agent reviews"}
	}
	key := ledger.Key(pr.URL, "review", pr.HeadSHA)
	if in.Store.Done(key) {
		return Decision{Status: "reviewed at " + short(pr.HeadSHA)}
	}
	if r := in.Store.InFlightRequest(pr.URL, pr.HeadSHA, in.Now); r != nil {
		return Decision{Status: fmt.Sprintf("waiting on request %s (%s)", r.ID, r.Kind)}
	}
	return Decision{
		Kind: Request, Key: key, Status: "send review request for " + short(pr.HeadSHA),
		Request: &ledger.Request{
			Kind: "review", PRURL: pr.URL, Repo: pr.Repo, Head: pr.HeadSHA, Branch: pr.HeadRef,
			Brief: reviewBrief(pr), CreatedAt: in.Now,
		},
	}
}

// nudge applies the reviewer-chasing rules: wait Nudges.After for a human
// review, tag only humans who have not approved and whose turn it is, keep
// Nudges.Gap between nudges, nudge only in working hours, and ask the captain
// after Nudges.MaxAuto nudges.
func nudge(in Input) Decision {
	pr, cfg := in.PR, in.Config.Nudges
	mem := in.Store.PRs[pr.URL]
	if mem == nil {
		mem = &ledger.PRMemory{}
	}
	if !cfg.Enabled {
		return Decision{Status: "awaiting review; nudges are off"}
	}
	if mem.MuteNudges {
		return Decision{Status: "awaiting review; you stopped nudges on this PR"}
	}
	who, again, since := nudgeTargets(in)
	if len(who) == 0 {
		if since.IsZero() {
			return Decision{Status: "awaiting review; no human reviewer to nudge"}
		}
		return Decision{Status: "awaiting review since " + since.Format("Mon 15:04")}
	}
	if n := len(mem.Nudges); n > 0 && in.Now.Sub(mem.Nudges[n-1]) < cfg.Gap {
		return Decision{Status: "nudged " + mem.Nudges[n-1].Format("Mon 15:04") + "; next nudge after the gap"}
	}
	if !cfg.WorkingHours.Contains(in.Now) {
		return Decision{Status: "nudge due; waiting for working hours"}
	}
	sent := len(mem.Nudges)
	if sent >= cfg.MaxAuto+mem.ExtraNudges {
		return ask(in, "nudge", fmt.Sprint(sent),
			fmt.Sprintf("%s still has no review from %s after %d nudges.", ref(pr), strings.Join(who, " "), sent),
			[]string{"nudge again", "stop nudging this PR"})
	}
	family := FirstLook
	if again {
		family = LookAgain
	}
	return Decision{
		Kind: Nudge, Key: ledger.Key(pr.URL, "nudge", fmt.Sprint(sent)), Status: "nudge " + strings.Join(who, " "),
		NudgeFamily: family, NudgeWho: who,
	}
}

// nudgeTargets returns the @-mentions that are due, whether any of them
// already reviewed (so the nudge asks for another look), and the earliest
// time anyone started waiting.
func nudgeTargets(in Input) (who []string, again bool, since time.Time) {
	pr, cfg := in.PR, in.Config
	latest := map[string]gh.Review{}
	for _, rv := range pr.Reviews {
		latest[strings.ToLower(rv.Login)] = rv
	}
	candidates := map[string]bool{}
	for _, rr := range pr.RequestedReviewers {
		if rr.IsBot || (rr.IsTeam && !cfg.Nudges.TagTeams) {
			continue
		}
		candidates[rr.Login] = true
	}
	for _, rv := range pr.Reviews {
		if !rv.IsBot && rv.State != "APPROVED" {
			candidates[rv.Login] = true
		}
	}
	logins := make([]string, 0, len(candidates))
	for login := range candidates {
		if !strings.EqualFold(login, cfg.Me) && !strings.EqualFold(login, pr.Author) {
			logins = append(logins, login)
		}
	}
	sort.Strings(logins)
	for _, login := range logins {
		waiting, reviewedBefore := pr.ReadyAt, false
		if rv, ok := latest[strings.ToLower(login)]; ok {
			if rv.State == "APPROVED" || !pr.LastPushAt.After(rv.SubmittedAt) {
				continue // approved, or the author has not responded since their review
			}
			waiting, reviewedBefore = pr.LastPushAt, true
		}
		if since.IsZero() || waiting.Before(since) {
			since = waiting
		}
		if in.Now.Sub(waiting) >= cfg.Nudges.After {
			who = append(who, "@"+login)
			again = again || reviewedBefore
		}
	}
	return who, again, since
}

// NudgeBody fills a template.
func NudgeBody(template string, who []string) string {
	return strings.ReplaceAll(template, "{who}", strings.Join(who, " "))
}

func threadsFingerprint(threads []gh.Thread) string {
	ids := make([]string, 0, len(threads))
	for _, t := range threads {
		ids = append(ids, t.LastCommentID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func ref(pr gh.PR) string { return fmt.Sprintf("%s#%d %q", pr.Repo, pr.Number, pr.Title) }

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func rebaseBrief(pr gh.PR) string {
	return fmt.Sprintf("PR %s has merge conflicts with `%s`.\n"+
		"Rebase the branch onto the latest `origin/%s`, resolve the conflicts keeping the intent of both sides, run the repo's gate, and push with `--force-with-lease`.\n"+
		"If a conflict needs a product decision, report needs-decision instead of guessing.",
		pr.URL, pr.BaseRef, pr.BaseRef)
}

func ciBrief(pr gh.PR, failed []gh.Check) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CI failed on PR %s at %s. Failing checks:\n", pr.URL, short(pr.HeadSHA))
	for _, c := range failed {
		fmt.Fprintf(&b, "- %s: %s\n", c.Name, c.URL)
	}
	b.WriteString("Find the cause, fix it on the PR branch, run the repo's gate, and push.\n" +
		"If the failure has nothing to do with this PR (a flake, a broken base branch, CI infrastructure), change nothing and report `done: no change needed` with the evidence.")
	return b.String()
}

func repliesBrief(pr gh.PR, threads []gh.Thread) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PR %s has %d unresolved review threads waiting on the author:\n", pr.URL, len(threads))
	for _, t := range threads {
		fmt.Fprintf(&b, "- %s (last comment by %s)\n", t.URL, t.LastAuthor)
	}
	b.WriteString("Use the pr-polish skill to address them: make the code changes that are warranted, run the repo's gate, and push.\n" +
		"Draft a reply for every thread, but post nothing; the brief's rules say where the drafts go.")
	return b.String()
}

func reviewBrief(pr gh.PR) string {
	return fmt.Sprintf("Review PR %s by %s at head %s with the /review skill.\n"+
		"Read only: post nothing on GitHub and approve nothing.\n"+
		"Judge whether the diff itself is sound. Ignore linter, formatting and lint-check CI failures; never request changes for them.\n"+
		"If the diff is sound and the only thing holding it back is another PR that must merge first, recommend approve and name that PR; a merge-order dependency is not a reason to only comment.\n"+
		"Write the findings to your report, blocking issues first, each with file:line, then end with one recommendation: approve, comment, or request changes, and why.",
		pr.URL, pr.Author, pr.HeadSHA)
}
