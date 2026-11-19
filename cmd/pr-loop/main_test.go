package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
)

// fakeGitHub answers PRState from states (OPEN when missing, an error for
// "ERROR"); any other call panics, since the commands under test must not
// need the rest of GitHub.
type fakeGitHub struct {
	gh.Client
	states map[string]string
	mu     sync.Mutex
	asked  []string
}

func (f *fakeGitHub) PRState(_ context.Context, url string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, url)
	switch state := f.states[url]; state {
	case "":
		return "OPEN", nil
	case "ERROR":
		return "", errors.New("HTTP 401: Bad credentials")
	default:
		return state, nil
	}
}

const prURL = "https://github.com/acme/api/pull/1"

// setup writes a config whose firstmate home is a temp dir, seeds the ledger
// with the given requests, and returns the config path and ledger dir.
func setup(t *testing.T, requests ...ledger.Request) (string, string) {
	t.Helper()
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("me: pa3ng\nmode: act\nfmHome: "+home+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "state", "pr-loop")
	file, err := ledger.Open(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	store, err := file.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range requests {
		store.AddRequest(r)
	}
	if err := file.Save(store); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dir
}

func runCmd(t *testing.T, github gh.Client, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(args, &out, github)
	return out.String(), err
}

func TestReadsDoNotWaitForTheLedgerLock(t *testing.T) {
	cfgPath, dir := setup(t,
		ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: time.Now()},
		ledger.Request{Kind: "review", PRURL: "https://github.com/acme/api/pull/2", Head: "h2", CreatedAt: time.Now()},
	)
	held, err := ledger.Open(dir, true) // a tick in the middle of its work
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	// The merged PR makes requests want to record a skip; it must not wait
	// for the lock to do so.
	github := &fakeGitHub{states: map[string]string{"https://github.com/acme/api/pull/2": "MERGED"}}
	for _, cmd := range []string{"requests", "pending"} {
		done := make(chan error, 1)
		var out string
		go func() {
			var err error
			out, err = runCmd(t, github, "--config", cfgPath, cmd)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", cmd, err)
			}
			if out == "" || strings.Contains(out, "pull/2") {
				t.Fatalf("%s printed %q, want only the open PR's request", cmd, out)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s waited on the ledger lock", cmd)
		}
	}
}

func TestRequestsPrintsAnEmptyList(t *testing.T) {
	cfgPath, _ := setup(t)
	out, err := runCmd(t, &fakeGitHub{}, "--config", cfgPath, "requests")
	if err != nil {
		t.Fatal(err)
	}
	var list []any
	if err := json.Unmarshal([]byte(out), &list); err != nil || list == nil {
		t.Fatalf("requests printed %q, want []", out)
	}
}

func TestLogLinesStartWithAUTCTimestamp(t *testing.T) {
	var out bytes.Buffer
	at := time.Date(2026, 11, 19, 17, 5, 17, 0, time.FixedZone("CST", -6*3600))
	w := logWriter{&out, func() time.Time { return at }}
	if _, err := w.Write([]byte("taking snapshot: gh api graphql: exit status 1:\nmore detail\n")); err != nil {
		t.Fatal(err)
	}
	want := "2026-11-19T23:05:17Z pr-loop: taking snapshot: gh api graphql: exit status 1: more detail\n"
	if out.String() != want {
		t.Fatalf("log line = %q, want %q", out.String(), want)
	}
}

func TestRequestsSkipsRequestsForMergedOrClosedPRs(t *testing.T) {
	merged, closed := "https://github.com/acme/api/pull/2", "https://github.com/acme/api/pull/3"
	at := time.Now()
	cfgPath, dir := setup(t,
		ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: at},
		ledger.Request{Kind: "review", PRURL: merged, Head: "h2", CreatedAt: at},
		ledger.Request{Kind: "review", PRURL: closed, Head: "h3", CreatedAt: at},
	)
	github := &fakeGitHub{states: map[string]string{merged: "MERGED", closed: "CLOSED"}}
	out, err := runCmd(t, github, "--config", cfgPath, "requests")
	if err != nil {
		t.Fatal(err)
	}
	var listed []ledger.Request
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].PRURL != prURL {
		t.Fatalf("requests listed %+v, want only the open PR's", listed)
	}
	store, err := ledger.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Requests[1].Skipped + "|" + store.Requests[2].Skipped; got != "pr merged|pr closed" {
		t.Fatalf("skip reasons = %q, want pr merged|pr closed", got)
	}

	github.asked = nil
	if _, err := runCmd(t, github, "--config", cfgPath, "requests"); err != nil {
		t.Fatal(err)
	}
	if len(github.asked) != 1 {
		t.Fatalf("second read checked %v; skipped requests must not come back", github.asked)
	}
}

func TestRequestsKeepsARequestWhenTheStateCheckFails(t *testing.T) {
	cfgPath, _ := setup(t, ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: time.Now()})
	out, err := runCmd(t, &fakeGitHub{states: map[string]string{prURL: "ERROR"}}, "--config", cfgPath, "requests")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, prURL) {
		t.Fatalf("requests dropped a request on a failed state check:\n%s", out)
	}
}

func TestClaimRefusesAMergedPR(t *testing.T) {
	cfgPath, dir := setup(t, ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: time.Now()})
	github := &fakeGitHub{states: map[string]string{prURL: "MERGED"}}
	_, err := runCmd(t, github, "--config", cfgPath, "claim", "r1", "task-1")
	if err == nil || !strings.Contains(err.Error(), "pr merged") {
		t.Fatalf("claim err = %v, want a refusal naming the merge", err)
	}
	store, err := ledger.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r := store.Requests[0]; r.ClaimedBy != "" || r.Skipped != "pr merged" {
		t.Fatalf("request = %+v, want unclaimed and skipped", r)
	}

	github.states = nil
	cfgPath, _ = setup(t, ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: time.Now()})
	if _, err := runCmd(t, github, "--config", cfgPath, "claim", "r1", "task-1"); err != nil {
		t.Fatalf("claim of an open PR: %v", err)
	}
}
