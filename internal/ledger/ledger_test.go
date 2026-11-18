package ledger

import (
	"testing"
	"time"
)

func TestPruneWaitsBeforeForgettingAMissingPR(t *testing.T) {
	const url = "https://github.com/acme/api/pull/1"
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	s := newStore()
	key := Key(url, "rebase", "h1")
	s.Record(key, now)
	r := s.AddRequest(Request{PRURL: url, Head: "h1", CreatedAt: now})
	s.Prune(map[string]bool{url: true}, now)

	s.Prune(map[string]bool{}, now.Add(5*time.Minute)) // one empty search
	if !s.Done(key) || r.Skipped != "" {
		t.Fatal("a single missing snapshot wiped the PR's ledger")
	}

	s.Prune(map[string]bool{}, now.Add(time.Hour))
	if s.Done(key) || r.Skipped == "" {
		t.Fatal("a PR gone for an hour was not forgotten")
	}
}
