package gh

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestTransient(t *testing.T) {
	for msg, want := range map[string]bool{
		`gh api graphql: exit status 1: Post "https://api.github.com/graphql": read tcp 10.0.0.2:5123->140.82.112.6:443: read: connection reset by peer`: true,
		"gh api graphql: exit status 1: HTTP 502: Bad Gateway":                                         true,
		"gh api graphql: exit status 1: HTTP 504: Gateway Timeout":                                     true,
		"gh api graphql: exit status 1: HTTP 403: You have exceeded a secondary rate limit":            true,
		"gh api graphql: exit status 1: dial tcp: lookup api.github.com: no such host":                 true,
		"gh api graphql: exit status 1: Something went wrong while executing your query.":              true,
		"gh api graphql: exit status 1: HTTP 401: Bad credentials":                                     false,
		"gh api graphql: exit status 1: HTTP 422: Validation Failed":                                   false,
		"gh pr view: exit status 1: GraphQL: Could not resolve to a PullRequest with the number of 9.": false,
	} {
		if got := Transient(errors.New(msg)); got != want {
			t.Errorf("Transient(%q) = %v, want %v", msg, got, want)
		}
	}
}

// fakeRunner fails with errs in order, then succeeds.
func fakeRunner(errs ...error) (CLI, *int, *[]time.Duration) {
	calls, slept := 0, []time.Duration{}
	c := CLI{
		Exec: func(context.Context, ...string) ([]byte, error) {
			calls++
			if calls <= len(errs) {
				return nil, errs[calls-1]
			}
			return []byte("ok"), nil
		},
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil },
	}
	return c, &calls, &slept
}

func TestRunRetriesTransientFailuresWithBackoff(t *testing.T) {
	network := errors.New(`Post "https://api.github.com/graphql": read tcp: connection reset by peer`)
	c, calls, slept := fakeRunner(network, errors.New("HTTP 502: Bad Gateway"))
	out, err := c.run(context.Background(), "api", "graphql")
	if err != nil || string(out) != "ok" {
		t.Fatalf("run = %q, %v; want success on the third attempt", out, err)
	}
	if *calls != 3 || !slices.Equal(*slept, []time.Duration{time.Second, 3 * time.Second}) {
		t.Fatalf("calls=%d slept=%v, want 3 calls with 1s then 3s between", *calls, *slept)
	}
}

func TestRunGivesUpAfterThreeAttempts(t *testing.T) {
	network := errors.New("HTTP 504: Gateway Timeout")
	c, calls, _ := fakeRunner(network, network, network, network)
	if _, err := c.run(context.Background(), "api", "graphql"); !errors.Is(err, network) {
		t.Fatalf("err = %v, want the last failure", err)
	}
	if *calls != 3 {
		t.Fatalf("calls = %d, want 3", *calls)
	}
}

func TestRunDoesNotRetryAuthErrors(t *testing.T) {
	c, calls, slept := fakeRunner(errors.New("HTTP 401: Bad credentials"))
	if _, err := c.run(context.Background(), "api", "graphql"); err == nil {
		t.Fatal("auth error swallowed")
	}
	if *calls != 1 || len(*slept) != 0 {
		t.Fatalf("calls=%d slept=%v, want one attempt and no wait", *calls, *slept)
	}
}

func TestCommentIsNotRetried(t *testing.T) {
	c, calls, _ := fakeRunner(errors.New("read tcp: connection reset by peer"))
	if err := c.Comment(context.Background(), "https://github.com/acme/api/pull/1", "hi"); err == nil {
		t.Fatal("comment error swallowed")
	}
	if *calls != 1 {
		t.Fatalf("calls = %d; a comment that may have posted must not be repeated", *calls)
	}
}

func TestToPRAuthorBot(t *testing.T) {
	tests := []struct {
		name    string
		author  actor
		allowed []string
		want    bool
	}{
		{"bot author, not allowed", actor{"app/example-pipeline", "Bot"}, nil, true},
		{"bot author, allowed with app/ prefix", actor{"app/example-pipeline", "Bot"}, []string{"app/example-pipeline"}, false},
		{"bot author, allowed without prefix on config", actor{"app/example-pipeline", "Bot"}, []string{"Example-Pipeline"}, false},
		{"bot author, allowed without prefix on login", actor{"example-pipeline", "Bot"}, []string{"app/example-pipeline"}, false},
		{"bot author, other bot allowed", actor{"app/other-bot", "Bot"}, []string{"example-pipeline"}, true},
		{"[bot] suffix author, allowed", actor{"example-pipeline[bot]", ""}, []string{"example-pipeline[bot]"}, false},
		{"human author", actor{"alice", "User"}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := prNode{Author: tt.author}.toPR(SnapshotQuery{ReviewBotAuthors: tt.allowed})
			if pr.AuthorBot != tt.want {
				t.Fatalf("AuthorBot = %v, want %v", pr.AuthorBot, tt.want)
			}
		})
	}
}
