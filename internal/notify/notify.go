// Package notify tells Infinitary's first mate about new pr-loop work through
// the Infinitary command's inbox (`infinitary-axi note`). Each note carries a
// stable request id, so the inbox records it once however often a tick sends it.
package notify

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/pa3ng/pr-loop/internal/ledger"
)

// Note is one inbox event.
type Note struct {
	ID   string // stable: the inbox records a repeated id once
	Text string
}

// infinitaryPrefix marks branches Infinitary tasks opened. Infinitary already
// follows the captain's own pull requests on them, so a note would duplicate
// that work. Review requests are the exception: they are always for someone
// else's pull request, which Infinitary does not follow.
const infinitaryPrefix = "inf/"

// Notes lists one note per open request and per pending desk question, leaving
// out the captain's own pull requests on Infinitary's branches.
func Notes(store *ledger.Store) []Note {
	var out []Note
	for _, r := range store.Requests {
		if !r.Open() || (r.Kind != "review" && strings.HasPrefix(r.Branch, infinitaryPrefix)) {
			continue
		}
		brief, _, _ := strings.Cut(r.Brief, "\n")
		out = append(out, Note{
			ID:   fmt.Sprintf("pr-loop:request:%s@%.12s", r.ID, r.Head),
			Text: fmt.Sprintf("pr-loop request %s (%s) on %s: %s. Claim with: pr-loop claim %s <task>", r.ID, r.Kind, r.PRURL, brief, r.ID),
		})
	}
	for _, q := range store.Questions {
		if !q.Pending() || strings.HasPrefix(q.Branch, infinitaryPrefix) {
			continue
		}
		opts := make([]string, len(q.Options))
		for i, o := range q.Options {
			opts[i] = fmt.Sprintf("%d) %s", i+1, o)
		}
		out = append(out, Note{
			ID:   fmt.Sprintf("pr-loop:question:%d", q.Number),
			Text: fmt.Sprintf("pr-loop desk question %d on %s: %s Options: %s. The captain answers with: pr-loop answer %d <option> [note]", q.Number, q.PRURL, q.Text, strings.Join(opts, " "), q.Number),
		})
	}
	return out
}

// Send runs `<command> note --source pr-loop --request-id <id> <text>` per
// note. A closed app answers NO_CHANNEL with exit 1; the next tick resends.
func Send(ctx context.Context, command string, notes []Note, run func(ctx context.Context, name string, args ...string) error) error {
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) error {
			out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
			if err != nil {
				// The command explains refusals (NO_CHANNEL, off, bad id) on its output.
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	for _, n := range notes {
		if err := run(ctx, command, "note", "--source", "pr-loop", "--request-id", n.ID, n.Text); err != nil {
			return fmt.Errorf("noting %s in Infinitary: %w", n.ID, err)
		}
	}
	return nil
}
