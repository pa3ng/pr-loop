// Package loop runs one tick: snapshot every open PR, classify each into one
// state, apply the captain's desk answers, pick at most one action per PR,
// check the ledger so nothing repeats, then act (or, in observe mode, only
// report what it would do).
package loop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pa3ng/pr-loop/internal/classify"
	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/desk"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
	"github.com/pa3ng/pr-loop/internal/policy"
	"github.com/pa3ng/pr-loop/internal/trace"
)

// Loop holds the tick's dependencies.
type Loop struct {
	Config config.Config
	GitHub gh.Client
	Now    func() time.Time
	// CheckCommand is what firstmate's watcher runs to learn about pending
	// work; empty skips writing the check script (tests).
	CheckCommand string
}

// LedgerDir is where the ledger and action log live.
func LedgerDir(cfg config.Config) string { return filepath.Join(cfg.FMHome, "state", "pr-loop") }

// DeskPath is the desk file firstmate shows the captain.
func DeskPath(cfg config.Config) string { return filepath.Join(cfg.FMHome, "data", "pr-desk.md") }

// CheckScriptPath follows firstmate's state/<id>.check.sh watcher contract.
func CheckScriptPath(cfg config.Config) string {
	return filepath.Join(cfg.FMHome, "state", "pr-loop.check.sh")
}

type tracked struct {
	pr     gh.PR
	result classify.Result
	footer trace.Footer
}

// Tick runs once against a locked store: Snapshot, then Apply.
func (l *Loop) Tick(ctx context.Context, store *ledger.Store) error {
	prs, err := l.Snapshot(ctx)
	return l.Apply(ctx, store, prs, err)
}

// Snapshot fetches every open PR the loop follows. It needs no ledger, so a
// caller takes it before locking and keeps the lock short.
func (l *Loop) Snapshot(ctx context.Context) ([]gh.PR, error) {
	return l.GitHub.Snapshot(ctx, gh.SnapshotQuery{
		Me: l.Config.Me, Orgs: l.Config.Orgs, Bots: l.Config.Bots,
		ReviewBotAuthors: l.Config.ReviewBotAuthors,
		ReviewedSince:    l.Now().AddDate(0, 0, -l.Config.Reviews.ReviewedWithinDays),
	})
}

// Apply runs the rest of a tick against a locked store, given the result of
// Snapshot. A snapshot error is shown on the desk and returned.
func (l *Loop) Apply(ctx context.Context, store *ledger.Store, prs []gh.PR, err error) error {
	now := l.Now()
	act := l.Config.Mode == config.ModeAct
	if err != nil {
		if deskErr := l.writeDesk(store, nil, now, err.Error()); deskErr != nil {
			return fmt.Errorf("taking snapshot: %w (and writing desk: %v)", err, deskErr)
		}
		return fmt.Errorf("taking snapshot: %w", err)
	}

	byURL := map[string]tracked{}
	open := map[string]bool{}
	for _, pr := range prs {
		footer, _ := trace.Parse(pr.Body)
		byURL[pr.URL] = tracked{
			pr:     pr,
			result: classify.Classify(pr, classify.Rules{Me: l.Config.Me, IgnoredCheck: l.Config.IgnoredCheck}),
			footer: footer,
		}
		open[pr.URL] = true
	}

	if act {
		l.applyAnswers(ctx, store, byURL, now)
	}
	closeStaleQuestions(store, byURL)

	var rows []desk.Row
	reviewsSent := 0
	for _, pr := range prs {
		t := byURL[pr.URL]
		d := policy.Decide(policy.Input{PR: pr, Result: t.result, Footer: t.footer, Store: store, Config: l.Config, Now: now})
		status := d.Status
		isReview := d.Kind == policy.Request && d.Request.Kind == "review"
		switch {
		case isReview && reviewsSent >= l.Config.Reviews.MaxPerTick:
			status = "review queued for a later tick"
		case d.Kind == policy.None:
		case !act:
			status = "would " + d.Status
		default:
			status = "did: " + d.Status
			if isReview {
				reviewsSent++
			}
			if err := l.execute(ctx, store, pr, d, now); err != nil {
				mem := store.PR(pr.URL)
				mem.LastError, mem.LastErrorAt = err.Error(), now
				status = "failed: " + err.Error()
			}
		}
		if mem := store.PRs[pr.URL]; mem != nil && mem.Note != "" {
			status += " (" + mem.Note + ")"
		}
		rows = append(rows, desk.Row{
			Ref: fmt.Sprintf("%s#%d %q", pr.Repo, pr.Number, pr.Title), URL: pr.URL, Role: string(pr.Role),
			State: string(t.result.State), Status: status, Risk: string(t.footer.Risk),
		})
	}

	store.Prune(open, now)
	if err := l.writeDesk(store, rows, now, ""); err != nil {
		return fmt.Errorf("writing desk: %w", err)
	}
	return l.syncCheckScript(act)
}

func (l *Loop) execute(ctx context.Context, store *ledger.Store, pr gh.PR, d policy.Decision, now time.Time) error {
	mem := store.PR(pr.URL)
	switch d.Kind {
	case policy.Rerun:
		for _, id := range d.RunIDs {
			if err := l.GitHub.RerunFailed(ctx, pr.Repo, id); err != nil {
				return fmt.Errorf("re-running failed jobs: %w", err)
			}
		}
	case policy.Request:
		r := store.AddRequest(*d.Request)
		if r.Kind != "review" {
			mem.FixesSent++
		}
	case policy.Nudge:
		templates := l.Config.Nudges.FirstLook
		if d.NudgeFamily == policy.LookAgain {
			templates = l.Config.Nudges.LookAgain
		}
		body := policy.NudgeBody(templates[store.NextTemplate(d.NudgeFamily, len(templates))], d.NudgeWho)
		if err := l.GitHub.Comment(ctx, pr.URL, body); err != nil {
			return fmt.Errorf("nudging reviewers: %w", err)
		}
		mem.Nudges = append(mem.Nudges, now)
	case policy.Ask:
		store.Ask(*d.Question)
	}
	store.Record(d.Key, now)
	mem.LastError = ""
	return l.logAction(now, pr.URL, d)
}

// applyAnswers carries out the captain's desk answers. A merge answer is
// re-checked against the fresh snapshot, so a PR that went red or moved since
// the question was asked is held, not merged.
func (l *Loop) applyAnswers(ctx context.Context, store *ledger.Store, byURL map[string]tracked, now time.Time) {
	for _, q := range store.Questions {
		if q.Answer == nil || q.Applied {
			continue
		}
		q.Applied = true
		mem := store.PR(q.PRURL)
		t, open := byURL[q.PRURL]
		if !open {
			continue
		}
		if q.Answer.Note != "" {
			store.AddRequest(ledger.Request{
				Kind: "captain-note", PRURL: q.PRURL, Repo: t.pr.Repo, Head: t.pr.HeadSHA, Branch: t.pr.HeadRef,
				Session: t.footer.Session, Task: t.footer.Task, Risk: string(t.footer.Risk), CreatedAt: now,
				Brief: fmt.Sprintf("The captain answered desk question %d with a note instead of an option.\nQuestion: %s\nOptions: %v\nNote: %s\nAct on the note for PR %s.",
					q.Number, q.Text, q.Options, q.Answer.Note, q.PRURL),
			})
			mem.Note = fmt.Sprintf("your note on question %d went to firstmate", q.Number)
			continue
		}
		switch q.Kind + ":" + fmt.Sprint(q.Answer.Choice) {
		case "merge:1":
			mem.Note = l.merge(ctx, t, q)
			if mem.Note == "" {
				mem.MergeQueued = q.Head
			}
		case "merge:2":
			mem.HeldHead = q.Head
		case "fix-cap:1":
			mem.ExtraFixes++
		case "fix-cap:2":
			mem.MuteFixes = true
		case "nudge:1":
			mem.ExtraNudges++
		case "nudge:2":
			mem.MuteNudges = true
		}
	}
}

// merge returns why it held the merge, or "" once auto-merge is enabled.
func (l *Loop) merge(ctx context.Context, t tracked, q *ledger.Question) string {
	pr := t.pr
	if pr.HeadSHA != q.Head {
		return fmt.Sprintf("held merge from question %d: new commits since you answered", q.Number)
	}
	if t.result.State != classify.StateReadyToMerge {
		return fmt.Sprintf("held merge from question %d: PR is now %s", q.Number, t.result.State)
	}
	if len(pr.MergeMethods) == 0 {
		return "held merge: repo allows no merge method"
	}
	if pr.MergeState == "BEHIND" {
		if err := l.GitHub.UpdateBranch(ctx, pr.URL); err != nil {
			return "held merge: " + err.Error()
		}
	}
	if err := l.GitHub.EnableAutoMerge(ctx, pr.URL, pr.MergeMethods[0]); err != nil {
		return "held merge: " + err.Error()
	}
	return ""
}

// closeStaleQuestions retires questions whose premise no longer holds.
func closeStaleQuestions(store *ledger.Store, byURL map[string]tracked) {
	fixStates := map[classify.State]bool{classify.StateConflict: true, classify.StateCIRed: true, classify.StateNeedsReplies: true}
	for _, q := range store.Questions {
		if !q.Pending() {
			continue
		}
		t, open := byURL[q.PRURL]
		if !open {
			continue // Prune closes these
		}
		state := t.result.State
		switch {
		case q.Kind == "merge" && (state != classify.StateReadyToMerge || t.pr.HeadSHA != q.Head):
			q.Closed = "PR changed; now " + string(state)
		case q.Kind == "fix-cap" && !fixStates[state]:
			q.Closed = "PR no longer needs a fix"
		case q.Kind == "nudge" && state != classify.StateAwaitingReview:
			q.Closed = "PR is no longer waiting on review"
		}
	}
}

func (l *Loop) writeDesk(store *ledger.Store, rows []desk.Row, now time.Time, tickErr string) error {
	path := DeskPath(l.Config)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating desk dir: %w", err)
	}
	content := desk.Render(desk.View{
		UpdatedAt: now, Mode: string(l.Config.Mode), Error: tickErr, Rows: rows, Store: store,
		FMData: filepath.Join(l.Config.FMHome, "data"),
	})
	return ledger.WriteAtomic(path, []byte(content))
}

// syncCheckScript installs firstmate's watcher hook in act mode and removes it
// in observe mode, so observe mode never wakes firstmate.
func (l *Loop) syncCheckScript(act bool) error {
	if l.CheckCommand == "" {
		return nil
	}
	path := CheckScriptPath(l.Config)
	if !act {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing check script: %w", err)
		}
		return nil
	}
	script := "#!/usr/bin/env bash\n# Written by pr-loop: prints one line when the PR loop has work for firstmate.\nexec " + l.CheckCommand + " pending\n"
	if current, err := os.ReadFile(path); err == nil && string(current) == script {
		return nil
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return fmt.Errorf("writing check script: %w", err)
	}
	return nil
}

func (l *Loop) logAction(now time.Time, prURL string, d policy.Decision) error {
	f, err := os.OpenFile(filepath.Join(LedgerDir(l.Config), "actions.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening action log: %w", err)
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s\t%s\t%s\t%s\n", now.Format(time.RFC3339), d.Kind, prURL, d.Status); err != nil {
		return fmt.Errorf("writing action log: %w", err)
	}
	return nil
}
