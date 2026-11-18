package trace

import "testing"

func TestParse(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		want  Footer
		found bool
	}{
		{
			name: "full footer after template sections",
			body: "## Why changes are being made\nx\n## Changes\n- y\n\n<!-- agent-trace\nsession: 0a1b\ntask: ledg1-a1\nrisk: high\nrisk-reason: adds a migration\n-->\n",
			want: Footer{Session: "0a1b", Task: "ledg1-a1", Risk: RiskHigh, RiskReason: "adds a migration"}, found: true,
		},
		{
			name: "unknown session and bad risk stay empty",
			body: "<!-- agent-trace\r\nsession: unknown\r\ntask: t2\r\nrisk: spicy\r\n-->",
			want: Footer{Task: "t2"}, found: true,
		},
		{
			name: "last footer wins after a fix crewmate appends a new one",
			body: "<!-- agent-trace\nsession: old\n-->\ntext\n<!-- agent-trace\nsession: new\nrisk: Low\n-->",
			want: Footer{Session: "new", Risk: RiskLow}, found: true,
		},
		{name: "no footer", body: "<!-- some other comment -->", found: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := Parse(tt.body)
			if found != tt.found || got != tt.want {
				t.Fatalf("Parse() = %+v, %v; want %+v, %v", got, found, tt.want, tt.found)
			}
		})
	}
}
