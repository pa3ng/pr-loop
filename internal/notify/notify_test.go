package notify

import (
	"context"
	"os"
	"path/filepath"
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
			{ID: "r4", Kind: "review", PRURL: "https://github.com/o/r/pull/6", Head: "fedcba987654", Branch: "inf/colleague-work", Brief: "Review"},
		},
		Questions: []*ledger.Question{
			{Number: 3, Kind: "merge", PRURL: "https://github.com/o/r/pull/1", Text: "Merge it?", Options: []string{"merge", "hold"}},
			{Number: 5, Kind: "fix-cap", PRURL: "https://github.com/o/r/pull/4", Branch: "inf/fix-login", Text: "Cap?", Options: []string{"one more", "stop"}},
		},
	}
	notes := Notes(store)
	if len(notes) != 3 {
		t.Fatalf("want 3 notes (open request, review on an inf/ branch, pending question; own inf/ work skipped), got %d: %+v", len(notes), notes)
	}
	if notes[0].ID != "pr-loop:request:r1@abcdef012345" || notes[1].ID != "pr-loop:request:r4@fedcba987654" || notes[2].ID != "pr-loop:question:3" {
		t.Fatalf("unexpected ids: %q %q %q", notes[0].ID, notes[1].ID, notes[2].ID)
	}
	var calls [][]string
	err := Send(context.Background(), "infinitary-axi", notes, func(_ context.Context, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		return nil
	})
	if err != nil || len(calls) != 3 {
		t.Fatalf("send: %v, %d calls", err, len(calls))
	}
	if got := strings.Join(calls[2][:6], " "); got != "infinitary-axi note --source pr-loop --request-id pr-loop:question:3" {
		t.Fatalf("unexpected call: %q", got)
	}
}

func TestSendReportsCommandOutput(t *testing.T) {
	script := filepath.Join(t.TempDir(), "axi")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'NO_CHANNEL: infinitary-axi is off'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Send(context.Background(), script, []Note{{ID: "pr-loop:question:1", Text: "x"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "NO_CHANNEL: infinitary-axi is off") {
		t.Fatalf("want the command's own words in the error, got %v", err)
	}
}
