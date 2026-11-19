package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
)

// fakeGitHub fails every call: the commands under test must not need GitHub
// unless a test says so.
type fakeGitHub struct{ gh.Client }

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
	cfgPath, dir := setup(t, ledger.Request{Kind: "review", PRURL: prURL, Head: "h1", CreatedAt: time.Now()})
	held, err := ledger.Open(dir, true) // a tick in the middle of its work
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	for _, cmd := range []string{"requests", "pending"} {
		done := make(chan error, 1)
		var out string
		go func() {
			var err error
			out, err = runCmd(t, fakeGitHub{}, "--config", cfgPath, cmd)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", cmd, err)
			}
			if out == "" {
				t.Fatalf("%s printed nothing", cmd)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s waited on the ledger lock", cmd)
		}
	}
}

func TestRequestsPrintsAnEmptyList(t *testing.T) {
	cfgPath, _ := setup(t)
	out, err := runCmd(t, fakeGitHub{}, "--config", cfgPath, "requests")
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
