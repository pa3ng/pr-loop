package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/pa3ng/pr-loop/internal/ledger"
)

func TestNotesAndSend(t *testing.T) {
	store := &ledger.Store{
		Requests: []*ledger.Request{
			{ID: "r1", Kind: "fix-ci", PRURL: "https://github.com/o/r/pull/1", Head: "abcdef0123456789", Brief: "Fix CI\nmore"},
			{ID: "r2", Kind: "review", PRURL: "https://github.com/o/r/pull/2", ClaimedBy: "T-1"},
			{ID: "r3", Kind: "fix-ci", PRURL: "https://github.com/o/r/pull/4", Head: "1234567890ab", Branch: "inf/fix-login", Brief: "Fix CI"},
		},
		Questions: []*ledger.Question{
			{Number: 3, Kind: "merge", PRURL: "https://github.com/o/r/pull/1", Text: "Merge it?", Options: []string{"merge", "hold"}},
			{Number: 5, Kind: "fix-cap", PRURL: "https://github.com/o/r/pull/4", Branch: "inf/fix-login", Text: "Cap?", Options: []string{"one more", "stop"}},
		},
	}
	notes := Notes(store)
	if len(notes) != 2 {
		t.Fatalf("want 2 notes (open request, pending question; inf/ branches skipped), got %d: %+v", len(notes), notes)
	}
	if notes[0].ID != "pr-loop:request:r1@abcdef012345" || notes[1].ID != "pr-loop:question:3" {
		t.Fatalf("unexpected ids: %q %q", notes[0].ID, notes[1].ID)
	}
	var calls [][]string
	err := Send(context.Background(), "infinitary-axi", notes, func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	})
	if err != nil || len(calls) != 2 {
		t.Fatalf("send: %v, %d calls", err, len(calls))
	}
	if got := strings.Join(calls[1][:6], " "); got != "infinitary-axi note --source pr-loop --request-id pr-loop:question:3" {
		t.Fatalf("unexpected call: %q", got)
	}
}
