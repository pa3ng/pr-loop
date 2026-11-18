// Command pr-loop follows every open PR so the captain does not have to.
//
//	pr-loop tick                         one pass (launchd runs this every 5 minutes)
//	pr-loop pending                      firstmate watcher hook: one line when there is work
//	pr-loop desk [--ack]                 print the desk; --ack marks questions as relayed
//	pr-loop requests                     list requests waiting for firstmate (JSON)
//	pr-loop claim <request> <task-id>    firstmate took a request
//	pr-loop skip <request> <reason>      firstmate declined a request
//	pr-loop finish <request>             the crewmate working a request is done
//	pr-loop answer <question> <option> [note...]
//	pr-loop answer <question> <note...>  a note alone; it goes to firstmate
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
	"github.com/pa3ng/pr-loop/internal/loop"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "pr-loop:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("pr-loop", flag.ContinueOnError)
	configPath := fs.String("config", config.DefaultPath(), "config file")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parsing flags: %w", err)
	}
	args = fs.Args()
	if len(args) == 0 {
		return errors.New("usage: pr-loop [--config path] tick|pending|desk|requests|claim|skip|finish|answer")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	cmd, rest := args[0], args[1:]

	if cmd == "desk" && !(len(rest) == 1 && rest[0] == "--ack") {
		raw, err := os.ReadFile(loop.DeskPath(cfg))
		if err != nil {
			return fmt.Errorf("reading desk: %w", err)
		}
		fmt.Print(string(raw))
		return nil
	}

	// A periodic tick skips when another process holds the ledger; everything
	// else waits its turn.
	file, err := ledger.Open(loop.LedgerDir(cfg), cmd != "tick" && cmd != "pending")
	if errors.Is(err, ledger.ErrBusy) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening ledger: %w", err)
	}
	defer file.Close()
	store, err := file.Load()
	if err != nil {
		return fmt.Errorf("loading ledger: %w", err)
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding own path: %w", err)
	}
	l := &loop.Loop{Config: cfg, GitHub: gh.CLI{}, Now: time.Now, CheckCommand: shellQuote(self) + " --config " + shellQuote(*configPath)}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	switch cmd {
	case "tick":
		tickErr := l.Tick(ctx, store)
		if err := file.Save(store); err != nil {
			return fmt.Errorf("saving ledger: %w", err)
		}
		return tickErr
	case "pending":
		return pending(cfg, store)
	case "desk": // --ack
		for _, q := range store.Questions {
			if q.Pending() {
				q.Notified = true
			}
		}
	case "requests":
		var open []*ledger.Request
		for _, r := range store.Requests {
			if r.Open() {
				open = append(open, r)
			}
		}
		out, err := json.MarshalIndent(open, "", "  ")
		if err != nil {
			return fmt.Errorf("encoding requests: %w", err)
		}
		fmt.Println(string(out))
		return nil
	case "claim", "skip":
		if len(rest) < 2 {
			return fmt.Errorf("usage: pr-loop %s <request> <task-id|reason>", cmd)
		}
		r, err := store.Request(rest[0])
		if err != nil {
			return fmt.Errorf("finding request: %w", err)
		}
		if !r.Open() {
			return fmt.Errorf("request %s is already claimed or skipped", r.ID)
		}
		if cmd == "claim" {
			r.ClaimedBy, r.ClaimedAt = rest[1], time.Now()
		} else {
			r.Skipped = strings.Join(rest[1:], " ")
		}
	case "finish":
		if len(rest) != 1 {
			return errors.New("usage: pr-loop finish <request>")
		}
		r, err := store.Request(rest[0])
		if err != nil {
			return fmt.Errorf("finding request: %w", err)
		}
		r.FinishedAt = time.Now()
	case "answer":
		if err := answer(store, rest); err != nil {
			return err
		}
		if err := l.Tick(ctx, store); err != nil {
			fmt.Fprintln(os.Stderr, "pr-loop: answer recorded, but the follow-up tick failed:", err)
		}
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
	if err := file.Save(store); err != nil {
		return fmt.Errorf("saving ledger: %w", err)
	}
	return nil
}

func answer(store *ledger.Store, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: pr-loop answer <question> <option> [note...] | <question> <note...>")
	}
	n, err := strconv.Atoi(args[0])
	if err != nil {
		return fmt.Errorf("question number %q: %w", args[0], err)
	}
	q, err := store.Question(n)
	if err != nil {
		return fmt.Errorf("finding question: %w", err)
	}
	if !q.Pending() {
		return fmt.Errorf("question %d is no longer open", n)
	}
	a := &ledger.Answer{At: time.Now()}
	if choice, err := strconv.Atoi(args[1]); err == nil {
		if choice < 1 || choice > len(q.Options) {
			return fmt.Errorf("question %d has options 1-%d", n, len(q.Options))
		}
		a.Choice = choice
		a.Note = strings.Join(args[2:], " ")
	} else {
		a.Note = strings.Join(args[1:], " ")
	}
	q.Answer = a
	return nil
}

// pending prints one line when firstmate has work, and nothing otherwise
// (firstmate's check-script contract).
func pending(cfg config.Config, store *ledger.Store) error {
	if cfg.Mode != config.ModeAct {
		return nil
	}
	requests, questions := 0, 0
	for _, r := range store.Requests {
		if r.Open() {
			requests++
		}
	}
	for _, q := range store.Questions {
		if q.Pending() && !q.Notified {
			questions++
		}
	}
	if requests+questions > 0 {
		fmt.Printf("pr-loop: %d requests, %d new desk questions\n", requests, questions)
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
