package desk

import (
	"strings"
	"testing"
	"time"

	"github.com/pa3ng/pr-loop/internal/ledger"
)

func TestRequestsShowOnlyLiveOrRecentlyDone(t *testing.T) {
	now := time.Date(2026, 11, 19, 17, 0, 0, 0, time.UTC)
	store := &ledger.Store{Requests: []*ledger.Request{
		{ID: "r1", Kind: "review", ClaimedBy: "t1", FinishedAt: now.Add(-25 * time.Hour)},
		{ID: "r2", Kind: "review", ClaimedBy: "t2", FinishedAt: now.Add(-time.Hour)},
		{ID: "r3", Kind: "review", Skipped: "pr merged", SkippedAt: now.Add(-48 * time.Hour)},
		{ID: "r4", Kind: "review", Skipped: "pr merged", SkippedAt: now.Add(-time.Hour)},
		{ID: "r5", Kind: "review", Skipped: "before skippedAt existed"},
		{ID: "r6", Kind: "rebase", ClaimedBy: "t6", ClaimedAt: now.Add(-72 * time.Hour)},
		{ID: "r7", Kind: "fix-ci", CreatedAt: now.Add(-72 * time.Hour)},
	}}
	out := Render(View{UpdatedAt: now, Mode: "act", Store: store})
	for id, want := range map[string]bool{"r1": false, "r2": true, "r3": false, "r4": true, "r5": false, "r6": true, "r7": true} {
		if got := strings.Contains(out, "- "+id+" "); got != want {
			t.Errorf("%s shown = %v, want %v\n%s", id, got, want, out)
		}
	}
	if !strings.Contains(out, "r4 review : skipped: pr merged") {
		t.Errorf("skipped request does not say why:\n%s", out)
	}
}
