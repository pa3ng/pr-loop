package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
)

type fakeGitHub struct {
	prs        []gh.PR
	comments   []string
	reruns     []int64
	autoMerged []string
	updated    []string
}

func (f *fakeGitHub) Snapshot(context.Context, gh.SnapshotQuery) ([]gh.PR, error) { return f.prs, nil }
func (f *fakeGitHub) Comment(_ context.Context, _ string, body string) error {
	f.comments = append(f.comments, body)
	return nil
}
func (f *fakeGitHub) RerunFailed(_ context.Context, _ string, id int64) error {
	f.reruns = append(f.reruns, id)
	return nil
}
func (f *fakeGitHub) UpdateBranch(_ context.Context, url string) error {
	f.updated = append(f.updated, url)
	return nil
}
func (f *fakeGitHub) PRState(context.Context, string) (string, error) { return "OPEN", nil }
func (f *fakeGitHub) EnableAutoMerge(_ context.Context, url, method string) error {
	f.autoMerged = append(f.autoMerged, url+" "+method)
	return nil
}

// Tuesday 10:00 UTC.
var now = time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

type harness struct {
	loop   *Loop
	github *fakeGitHub
	store  *ledger.Store
	home   string
}

func newHarness(t *testing.T, mode config.Mode, prs ...gh.PR) *harness {
	t.Helper()
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	yaml := "me: pa3ng\nmode: " + string(mode) + "\nfmHome: " + home + "\nnudges:\n  workingHours:\n    timeZone: UTC\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(LedgerDir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := ledger.Open(LedgerDir(cfg), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	store, err := file.Load()
	if err != nil {
		t.Fatal(err)
	}
	github := &fakeGitHub{prs: prs}
	return &harness{
		loop:   &Loop{Config: cfg, GitHub: github, Now: func() time.Time { return now }, CheckCommand: "/bin/pr-loop"},
		github: github, store: store, home: home,
	}
}

func (h *harness) tick(t *testing.T) {
	t.Helper()
	if err := h.loop.Tick(context.Background(), h.store); err != nil {
		t.Fatal(err)
	}
}

func approvedPR() gh.PR {
	return gh.PR{
		Role: gh.RoleAuthor, URL: "https://github.com/acme/api/pull/1", Repo: "acme/api", Number: 1, Title: "add thing",
		Author: "pa3ng", Mergeable: "MERGEABLE", ReviewDecision: "APPROVED", HeadSHA: "h1",
		MergeMethods: []string{"squash", "merge"}, ReadyAt: now.Add(-5 * time.Hour), LastPushAt: now.Add(-5 * time.Hour),
	}
}

func TestMergeAnswerEnablesAutoMergeWhenStillReady(t *testing.T) {
	pr := approvedPR()
	pr.MergeState = "BEHIND"
	h := newHarness(t, config.ModeAct, pr)
	h.tick(t)
	q := h.store.PendingQuestion(pr.URL, "merge")
	if q == nil {
		t.Fatal("no merge question asked")
	}
	q.Answer = &ledger.Answer{Choice: 1, At: now}
	h.tick(t)
	if len(h.github.updated) != 1 || len(h.github.autoMerged) != 1 || h.github.autoMerged[0] != pr.URL+" squash" {
		t.Fatalf("updated=%v autoMerged=%v, want branch update then squash auto-merge", h.github.updated, h.github.autoMerged)
	}
}

func TestMergeAnswerIsHeldWhenCIWentRed(t *testing.T) {
	pr := approvedPR()
	h := newHarness(t, config.ModeAct, pr)
	h.tick(t)
	q := h.store.PendingQuestion(pr.URL, "merge")
	q.Answer = &ledger.Answer{Choice: 1, At: now}

	h.github.prs[0].Checks = []gh.Check{{Name: "test", State: gh.CheckFail}}
	h.tick(t)
	if len(h.github.autoMerged) != 0 {
		t.Fatalf("merged a red PR: %v", h.github.autoMerged)
	}
	if note := h.store.PRs[pr.URL].Note; !strings.Contains(note, "held merge") {
		t.Fatalf("note = %q, want a held-merge explanation", note)
	}
}

func TestNoteWinsOverOption(t *testing.T) {
	pr := approvedPR()
	h := newHarness(t, config.ModeAct, pr)
	h.tick(t)
	q := h.store.PendingQuestion(pr.URL, "merge")
	q.Answer = &ledger.Answer{Choice: 1, Note: "wait for Amy's sign-off", At: now}
	h.tick(t)
	if len(h.github.autoMerged) != 0 {
		t.Fatal("merged despite a note")
	}
	var sawNote bool
	for _, r := range h.store.Requests {
		sawNote = sawNote || (r.Kind == "captain-note" && strings.Contains(r.Brief, "Amy"))
	}
	if !sawNote {
		t.Fatal("note was not sent to firstmate")
	}
}

func TestObserveModeWritesNothing(t *testing.T) {
	pr := approvedPR()
	pr.ReviewDecision = "REVIEW_REQUIRED"
	pr.RequestedReviewers = []gh.Reviewer{{Login: "bob"}}
	h := newHarness(t, config.ModeObserve, pr)
	h.tick(t)
	if len(h.github.comments) != 0 || len(h.store.Requests) != 0 || len(h.store.Actions) != 0 {
		t.Fatalf("observe mode acted: comments=%v requests=%d actions=%d", h.github.comments, len(h.store.Requests), len(h.store.Actions))
	}
	desk, err := os.ReadFile(DeskPath(h.loop.Config))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(desk), "would nudge @bob") {
		t.Fatalf("desk does not show the would-be nudge:\n%s", desk)
	}
	if _, err := os.Stat(CheckScriptPath(h.loop.Config)); !os.IsNotExist(err) {
		t.Fatal("observe mode installed firstmate's check script")
	}
}

func TestNudgePostsOnceAndRotatesWording(t *testing.T) {
	pr := approvedPR()
	pr.ReviewDecision = "REVIEW_REQUIRED"
	pr.RequestedReviewers = []gh.Reviewer{{Login: "bob"}}
	h := newHarness(t, config.ModeAct, pr)
	h.tick(t)
	h.tick(t)
	if len(h.github.comments) != 1 || !strings.HasPrefix(h.github.comments[0], "@bob ") {
		t.Fatalf("comments = %v, want exactly one nudge to @bob", h.github.comments)
	}
	if strings.Contains(h.github.comments[0], "Generated by an agent") {
		t.Fatal("nudge carries the sign-off line")
	}
	if h.store.TemplateCursor["first-look"] != 1 {
		t.Fatalf("template cursor = %d, want 1", h.store.TemplateCursor["first-look"])
	}
	if _, err := os.Stat(CheckScriptPath(h.loop.Config)); err != nil {
		t.Fatalf("act mode did not install firstmate's check script: %v", err)
	}
}

func TestReviewRequestsArriveGradually(t *testing.T) {
	var prs []gh.PR
	for _, n := range []string{"1", "2", "3"} {
		prs = append(prs, gh.PR{Role: gh.RoleReviewer, URL: "https://github.com/acme/api/pull/" + n, Author: "bob", HeadSHA: "h" + n,
			RequestedReviewers: []gh.Reviewer{{Login: "pa3ng"}}})
	}
	h := newHarness(t, config.ModeAct, prs...)
	h.tick(t)
	if len(h.store.Requests) != 2 {
		t.Fatalf("first tick sent %d review requests, want the per-tick cap of 2", len(h.store.Requests))
	}
	h.tick(t)
	if len(h.store.Requests) != 3 {
		t.Fatalf("second tick left %d review requests, want all 3", len(h.store.Requests))
	}
}
