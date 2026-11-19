// Package desk renders the captain's PR desk: numbered questions first, then
// one line per open PR saying what it waits on.
package desk

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pa3ng/pr-loop/internal/ledger"
)

// Row is one PR line.
type Row struct {
	Ref    string // repo#number title
	URL    string
	Role   string
	State  string
	Status string
	Risk   string
}

// View is everything on the desk.
type View struct {
	UpdatedAt time.Time
	Mode      string
	Error     string // a snapshot failure, shown at the top
	Rows      []Row
	Store     *ledger.Store
	FMData    string // firstmate data dir, to point at review reports
}

// showDoneFor is how long a finished or skipped request stays on the desk.
// The ledger keeps it longer.
const showDoneFor = 24 * time.Hour

// recent reports whether a request belongs on the desk: still waiting or
// being worked, or finished or skipped within showDoneFor.
func recent(r *ledger.Request, now time.Time) bool {
	switch {
	case r.Skipped != "":
		return now.Sub(r.SkippedAt) < showDoneFor
	case !r.FinishedAt.IsZero():
		return now.Sub(r.FinishedAt) < showDoneFor
	default:
		return true
	}
}

// Render returns the desk as markdown.
func Render(v View) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# PR desk\n\nUpdated %s. Mode: %s.\n", v.UpdatedAt.Format("Mon Jan 2 15:04"), v.Mode)
	if v.Mode == "observe" {
		b.WriteString("Observe mode: nothing is posted or sent; \"would\" lines show what act mode would do.\n")
	}
	if v.Error != "" {
		fmt.Fprintf(&b, "\n**Last tick failed:** %s\n", v.Error)
	}

	b.WriteString("\n## Questions\n\n")
	asked := false
	for _, q := range v.Store.Questions {
		if !q.Pending() {
			continue
		}
		asked = true
		fmt.Fprintf(&b, "%d. %s\n   %s\n", q.Number, q.Text, q.PRURL)
		for i, opt := range q.Options {
			fmt.Fprintf(&b, "   %d) %s\n", i+1, opt)
		}
	}
	if !asked {
		b.WriteString("None.\n")
	} else {
		b.WriteString("\nAnswer with `pr-loop answer <question> <option> [note]`. A note wins over the option.\n")
	}

	b.WriteString("\n## Requests to firstmate\n\n")
	listed := false
	for _, r := range v.Store.Requests {
		if !recent(r, v.UpdatedAt) {
			continue
		}
		line := ""
		switch {
		case r.Skipped != "":
			line = "skipped: " + r.Skipped
		case r.Open():
			line = "waiting for firstmate"
		case !r.FinishedAt.IsZero():
			line = "finished by " + r.ClaimedBy
		default:
			line = "claimed by " + r.ClaimedBy
		}
		if r.Kind == "review" && r.ClaimedBy != "" {
			report := filepath.Join(v.FMData, r.ClaimedBy, "report.md")
			if _, err := os.Stat(report); err == nil {
				line += "; report: " + report
			}
		}
		listed = true
		fmt.Fprintf(&b, "- %s %s %s: %s\n", r.ID, r.Kind, r.PRURL, line)
	}
	if !listed {
		b.WriteString("None.\n")
	}

	for _, role := range []string{"author", "reviewer"} {
		title := map[string]string{"author": "Your PRs", "reviewer": "Reviewing"}[role]
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		any := false
		for _, r := range v.Rows {
			if r.Role != role {
				continue
			}
			any = true
			risk := ""
			if r.Risk != "" {
				risk = " [" + r.Risk + "]"
			}
			fmt.Fprintf(&b, "- %s%s - %s: %s\n  %s\n", r.Ref, risk, r.State, r.Status, r.URL)
		}
		if !any {
			b.WriteString("None.\n")
		}
	}
	return b.String()
}
