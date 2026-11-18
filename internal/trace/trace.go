// Package trace reads the agent-trace footer a builder agent leaves at the end
// of a PR body (see the moov-pr-workflow-firstmate skill):
//
//	<!-- agent-trace
//	session: <claude session UUID>
//	task: <firstmate task ID>
//	risk: low|medium|high
//	risk-reason: <one line>
//	-->
package trace

import (
	"regexp"
	"strings"
)

// Risk is the builder's risk grade.
type Risk string

const (
	RiskUnknown Risk = ""
	RiskLow     Risk = "low"
	RiskMedium  Risk = "medium"
	RiskHigh    Risk = "high"
)

// Footer is the parsed agent-trace block. Missing fields stay empty.
type Footer struct {
	Session    string
	Task       string
	Risk       Risk
	RiskReason string
}

var block = regexp.MustCompile(`(?s)<!--\s*agent-trace\s*\n(.*?)-->`)

// Parse returns the last agent-trace footer in body, and false when there is none.
func Parse(body string) (Footer, bool) {
	matches := block.FindAllStringSubmatch(strings.ReplaceAll(body, "\r\n", "\n"), -1)
	if len(matches) == 0 {
		return Footer{}, false
	}
	var f Footer
	for _, line := range strings.Split(matches[len(matches)-1][1], "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "unknown" {
			value = ""
		}
		switch strings.TrimSpace(key) {
		case "session":
			f.Session = value
		case "task":
			f.Task = value
		case "risk":
			switch r := Risk(strings.ToLower(value)); r {
			case RiskLow, RiskMedium, RiskHigh:
				f.Risk = r
			}
		case "risk-reason":
			f.RiskReason = value
		}
	}
	return f, true
}
