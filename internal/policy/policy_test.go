package policy

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pa3ng/pr-loop/internal/classify"
	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
	"github.com/pa3ng/pr-loop/internal/trace"
)

// Tuesday 10:00 in UTC, inside working hours.
var tuesday10 = time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	path := t.TempDir() + "/config.yaml"
	if err := writeFile(path, "me: pa3ng\nmode: act\nnudges:\n  workingHours:\n    timeZone: UTC\n"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func decide(t *testing.T, pr gh.PR, store *ledger.Store, now time.Time, mut ...func(*config.Config)) Decision {
	t.Helper()
	cfg := testConfig(t)
	for _, m := range mut {
		m(&cfg)
	}
	if store == nil {
		store = emptyStore()
	}
	res := classify.Classify(pr, classify.Rules{Me: cfg.Me, IgnoredCheck: cfg.IgnoredCheck})
	footer, _ := trace.Parse(pr.Body)
	return Decide(Input{PR: pr, Result: res, Footer: footer, Store: store, Config: cfg, Now: now})
}

func emptyStore() *ledger.Store {
	return &ledger.Store{Actions: map[string]time.Time{}, PRs: map[string]*ledger.PRMemory{}, TemplateCursor: map[string]int{}}
}

func awaitingPR(readyAt time.Time) gh.PR {
	return gh.PR{
		Role: gh.RoleAuthor, URL: "https://github.com/acme/api/pull/1", Repo: "acme/api", Number: 1,
		Author: "pa3ng", Mergeable: "MERGEABLE", ReviewDecision: "REVIEW_REQUIRED",
		ReadyAt: readyAt, LastPushAt: readyAt, HeadSHA: "abc1234567", Body: "<!-- agent-trace\nsession: s-0\n-->",
		RequestedReviewers: []gh.Reviewer{{Login: "bob"}, {Login: "gemini-code-assist", IsBot: true}, {Login: "acme/ledger", IsTeam: true}},
	}
}

func TestNudgeRules(t *testing.T) {
	ready := tuesday10.Add(-5 * time.Hour)
	tests := []struct {
		name       string
		pr         gh.PR
		nudges     []time.Time
		now        time.Time
		wantKind   Kind
		wantWho    string
		wantFamily string
	}{
		{name: "first nudge after four hours tags humans only", pr: awaitingPR(ready), now: tuesday10, wantKind: Nudge, wantWho: "@bob", wantFamily: FirstLook},
		{name: "not before four hours", pr: awaitingPR(tuesday10.Add(-3 * time.Hour)), now: tuesday10, wantKind: None},
		{name: "not outside working hours", pr: awaitingPR(ready), now: tuesday10.Add(10 * time.Hour), wantKind: None},
		{name: "not on a weekend", pr: awaitingPR(ready.Add(-72 * time.Hour)), now: tuesday10.Add(-72 * time.Hour), wantKind: None},
		{name: "second nudge waits three days", pr: awaitingPR(ready.Add(-48 * time.Hour)), nudges: []time.Time{tuesday10.Add(-48 * time.Hour)}, now: tuesday10, wantKind: None},
		{name: "second nudge after three days", pr: awaitingPR(ready.Add(-80 * time.Hour)), nudges: []time.Time{tuesday10.Add(-73 * time.Hour)}, now: tuesday10, wantKind: Nudge, wantWho: "@bob"},
		{name: "third nudge asks the captain", pr: awaitingPR(ready.Add(-200 * time.Hour)), nudges: []time.Time{tuesday10.Add(-150 * time.Hour), tuesday10.Add(-73 * time.Hour)}, now: tuesday10, wantKind: Ask},
		{
			name: "reviewer who commented and saw no push since is not nudged",
			pr: func() gh.PR {
				pr := awaitingPR(ready.Add(-24 * time.Hour))
				pr.RequestedReviewers = nil
				pr.Reviews = []gh.Review{{Login: "amy", State: "CHANGES_REQUESTED", SubmittedAt: ready}}
				return pr
			}(),
			now: tuesday10, wantKind: None,
		},
		{
			name: "reviewer whose comments were addressed gets a look-again nudge",
			pr: func() gh.PR {
				pr := awaitingPR(ready.Add(-24 * time.Hour))
				pr.RequestedReviewers = nil
				pr.Reviews = []gh.Review{{Login: "amy", State: "CHANGES_REQUESTED", SubmittedAt: ready.Add(-20 * time.Hour)}, {Login: "carl", State: "APPROVED"}}
				pr.LastPushAt = ready
				return pr
			}(),
			now: tuesday10, wantKind: Nudge, wantWho: "@amy", wantFamily: LookAgain,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := emptyStore()
			store.PR(tt.pr.URL).Nudges = tt.nudges
			got := decide(t, tt.pr, store, tt.now)
			if got.Kind != tt.wantKind {
				t.Fatalf("kind = %q (%s), want %q", got.Kind, got.Status, tt.wantKind)
			}
			if tt.wantWho != "" && strings.Join(got.NudgeWho, " ") != tt.wantWho {
				t.Fatalf("who = %v, want %s", got.NudgeWho, tt.wantWho)
			}
			if tt.wantFamily != "" && got.NudgeFamily != tt.wantFamily {
				t.Fatalf("family = %s, want %s", got.NudgeFamily, tt.wantFamily)
			}
		})
	}
}

func TestCIRedReRunsOnceThenSendsFixToBuilder(t *testing.T) {
	pr := awaitingPR(tuesday10)
	pr.Checks = []gh.Check{{Name: "test", State: gh.CheckFail, RunID: 42}, {Name: "lint", State: gh.CheckFail, RunID: 42}}
	pr.Body = "<!-- agent-trace\nsession: s-1\ntask: t-1\nrisk: low\n-->"
	store := emptyStore()

	first := decide(t, pr, store, tuesday10)
	if first.Kind != Rerun || len(first.RunIDs) != 1 || first.RunIDs[0] != 42 {
		t.Fatalf("first decision = %+v, want one rerun of run 42", first)
	}
	store.Record(first.Key, tuesday10)

	second := decide(t, pr, store, tuesday10)
	if second.Kind != Request || second.Request.Kind != "fix-ci" || second.Request.Session != "s-1" || second.Request.Task != "t-1" {
		t.Fatalf("second decision = %+v, want a fix-ci request routed to session s-1", second)
	}
	if !strings.Contains(second.Request.Brief, "test:") {
		t.Fatalf("brief does not list the failing check: %s", second.Request.Brief)
	}
}

func TestFixRequestGuards(t *testing.T) {
	pr := awaitingPR(tuesday10)
	pr.Mergeable = "CONFLICTING"
	tests := []struct {
		name     string
		setup    func(*ledger.Store)
		body     string
		wantKind Kind
	}{
		{name: "sends a rebase", setup: func(*ledger.Store) {}, wantKind: Request},
		{name: "never twice for the same head", setup: func(s *ledger.Store) { s.Record(ledger.Key(pr.URL, "rebase", pr.HeadSHA), tuesday10) }, wantKind: None},
		{name: "not while another request is in flight", setup: func(s *ledger.Store) {
			s.AddRequest(ledger.Request{PRURL: pr.URL, Head: pr.HeadSHA, Kind: "fix-ci", ClaimedBy: "t-2", ClaimedAt: tuesday10.Add(-time.Hour)})
		}, wantKind: None},
		{name: "a request on an older head is not in flight", setup: func(s *ledger.Store) {
			s.AddRequest(ledger.Request{PRURL: pr.URL, Head: "oldhead", Kind: "fix-ci", ClaimedBy: "t-2", ClaimedAt: tuesday10})
		}, wantKind: Request},
		{name: "asks past the cap", setup: func(s *ledger.Store) { s.PR(pr.URL).FixesSent = 3 }, wantKind: Ask},
		{name: "captain granted one more", setup: func(s *ledger.Store) { s.PR(pr.URL).FixesSent = 3; s.PR(pr.URL).ExtraFixes = 1 }, wantKind: Request},
		{name: "captain muted fixes", setup: func(s *ledger.Store) { s.PR(pr.URL).MuteFixes = true }, wantKind: None},
		{name: "no agent-trace session", setup: func(*ledger.Store) {}, body: "no footer", wantKind: None},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := emptyStore()
			tt.setup(store)
			pr := pr
			if tt.body != "" {
				pr.Body = tt.body
			}
			if got := decide(t, pr, store, tuesday10); got.Kind != tt.wantKind {
				t.Fatalf("kind = %q (%s), want %q", got.Kind, got.Status, tt.wantKind)
			}
		})
	}
}

func TestMergeQuestion(t *testing.T) {
	pr := awaitingPR(tuesday10)
	pr.ReviewDecision = "APPROVED"
	pr.Body = "<!-- agent-trace\nrisk: high\nrisk-reason: adds a migration\n-->"
	store := emptyStore()

	got := decide(t, pr, store, tuesday10)
	if got.Kind != Ask || !strings.Contains(got.Question.Text, "Risk: high - adds a migration") {
		t.Fatalf("decision = %+v, want a merge question naming the risk", got)
	}

	store.PR(pr.URL).HeldHead = pr.HeadSHA
	if got := decide(t, pr, store, tuesday10); got.Kind != None {
		t.Fatalf("held PR decision = %+v, want none", got)
	}
}

func TestReviewOncePerHead(t *testing.T) {
	pr := gh.PR{Role: gh.RoleReviewer, URL: "https://github.com/acme/api/pull/9", Author: "bob", HeadSHA: "h1", RequestedReviewers: []gh.Reviewer{{Login: "pa3ng"}}}
	store := emptyStore()
	got := decide(t, pr, store, tuesday10)
	if got.Kind != Request || got.Request.Kind != "review" {
		t.Fatalf("decision = %+v, want a review request", got)
	}
	store.Record(got.Key, tuesday10)
	if again := decide(t, pr, store, tuesday10); again.Kind != None {
		t.Fatalf("same head decision = %+v, want none", again)
	}
	pr.HeadSHA = "h2"
	if pushed := decide(t, pr, store, tuesday10); pushed.Kind != Request {
		t.Fatalf("new head decision = %+v, want a fresh review request", pushed)
	}
	brief := decide(t, pr, store, tuesday10).Request.Brief
	if !strings.Contains(brief, "Ignore linter") || !strings.Contains(brief, "merge-order dependency is not a reason to only comment") {
		t.Fatalf("review brief misses the lint or merge-order rule:\n%s", brief)
	}
	pr.Repo = "acme/platform-dev"
	skipped := decide(t, pr, store, tuesday10, func(c *config.Config) { c.Reviews.SkipRepos = []string{"ACME/platform-dev"} })
	if skipped.Kind != None {
		t.Fatalf("skipped repo decision = %+v, want none", skipped)
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o644) }
