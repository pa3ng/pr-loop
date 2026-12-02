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
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pa3ng/pr-loop/internal/config"
	"github.com/pa3ng/pr-loop/internal/gh"
	"github.com/pa3ng/pr-loop/internal/ledger"
	"github.com/pa3ng/pr-loop/internal/loop"
	"github.com/pa3ng/pr-loop/internal/notify"
)

func main() {
	log.SetFlags(0)
	log.SetOutput(logWriter{os.Stderr, time.Now})
	if err := run(os.Args[1:], os.Stdout, gh.CLI{}); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

// logWriter turns each log message into one line that starts with an RFC3339
// UTC timestamp, so the launchd log says when each failure happened.
type logWriter struct {
	w   io.Writer
	now func() time.Time
}

func (l logWriter) Write(p []byte) (int, error) {
	msg := strings.ReplaceAll(strings.TrimSpace(string(p)), "\n", " ")
	if _, err := fmt.Fprintf(l.w, "%s pr-loop: %s\n", l.now().UTC().Format(time.RFC3339), msg); err != nil {
		return 0, err
	}
	return len(p), nil
}

func run(args []string, stdout io.Writer, github gh.Client) error {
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
	dir := loop.LedgerDir(cfg)

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding own path: %w", err)
	}
	l := &loop.Loop{Config: cfg, GitHub: github, Now: time.Now, CheckCommand: shellQuote(self) + " --config " + shellQuote(*configPath)}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// The snapshot runs before the ledger is locked, and read-only commands
	// never take the lock, so nothing waits on a tick's GitHub search.
	switch cmd {
	case "tick":
		prs, snapErr := l.Snapshot(ctx)
		if err := update(dir, func(store *ledger.Store) error { return l.Apply(ctx, store, prs, snapErr) }); err != nil {
			return err
		}
		if cfg.Mode == config.ModeAct && cfg.Infinitary != "" {
			store, err := ledger.Read(dir)
			if err != nil {
				return fmt.Errorf("reading ledger: %w", err)
			}
			if err := notify.Send(ctx, cfg.Infinitary, notify.Notes(store), nil); err != nil {
				log.Print(err) // the inbox dedups by id, so the next tick retries safely
			}
		}
		return nil
	case "pending":
		store, err := ledger.Read(dir)
		if err != nil {
			return fmt.Errorf("reading ledger: %w", err)
		}
		return pending(stdout, cfg, store)
	case "desk":
		if !(len(rest) == 1 && rest[0] == "--ack") {
			raw, err := os.ReadFile(loop.DeskPath(cfg))
			if err != nil {
				return fmt.Errorf("reading desk: %w", err)
			}
			fmt.Fprint(stdout, string(raw))
			return nil
		}
		return update(dir, func(store *ledger.Store) error {
			for _, q := range store.Questions {
				if q.Pending() {
					q.Notified = true
				}
			}
			return nil
		})
	case "requests":
		store, err := ledger.Read(dir)
		if err != nil {
			return fmt.Errorf("reading ledger: %w", err)
		}
		var urls []string
		for _, r := range store.Requests {
			if r.Open() {
				urls = append(urls, r.PRURL)
			}
		}
		// A PR can merge between the tick that asked and firstmate reading
		// the request; those requests are retired, not handed out.
		gone := closedPRs(ctx, github, urls)
		if len(gone) > 0 {
			// Recording the skips must not wait on a writer either; the next
			// read records them if this one finds the ledger busy.
			err := updateIfFree(dir, func(store *ledger.Store) error { skipClosed(store, gone, time.Now()); return nil })
			if err != nil {
				return err
			}
		}
		open := []*ledger.Request{}
		for _, r := range store.Requests {
			if r.Open() && gone[r.PRURL] == "" {
				open = append(open, r)
			}
		}
		out, err := json.MarshalIndent(open, "", "  ")
		if err != nil {
			return fmt.Errorf("encoding requests: %w", err)
		}
		fmt.Fprintln(stdout, string(out))
		return nil
	case "claim", "skip":
		if len(rest) < 2 {
			return fmt.Errorf("usage: pr-loop %s <request> <task-id|reason>", cmd)
		}
		var gone map[string]string
		if cmd == "claim" {
			store, err := ledger.Read(dir)
			if err != nil {
				return fmt.Errorf("reading ledger: %w", err)
			}
			if r, err := store.Request(rest[0]); err == nil && r.Open() {
				gone = closedPRs(ctx, github, []string{r.PRURL})
			}
		}
		return update(dir, func(store *ledger.Store) error {
			r, err := store.Request(rest[0])
			if err != nil {
				return fmt.Errorf("finding request: %w", err)
			}
			if !r.Open() {
				return fmt.Errorf("request %s is already claimed or skipped", r.ID)
			}
			if reason := gone[r.PRURL]; reason != "" {
				r.Skip(reason, time.Now())
				return fmt.Errorf("request %s not claimed: %s (%s); marked skipped", r.ID, reason, r.PRURL)
			}
			if cmd == "claim" {
				r.ClaimedBy, r.ClaimedAt = rest[1], time.Now()
			} else {
				r.Skip(strings.Join(rest[1:], " "), time.Now())
			}
			return nil
		})
	case "finish":
		if len(rest) != 1 {
			return errors.New("usage: pr-loop finish <request>")
		}
		return update(dir, func(store *ledger.Store) error {
			r, err := store.Request(rest[0])
			if err != nil {
				return fmt.Errorf("finding request: %w", err)
			}
			r.FinishedAt = time.Now()
			return nil
		})
	case "answer":
		if err := update(dir, func(store *ledger.Store) error { return answer(store, rest) }); err != nil {
			return err
		}
		prs, snapErr := l.Snapshot(ctx)
		if err := update(dir, func(store *ledger.Store) error { return l.Apply(ctx, store, prs, snapErr) }); err != nil {
			log.Printf("answer recorded, but the follow-up tick failed: %v", err)
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// stateCheckBudget bounds the PR state checks in requests and claim, so a
// caller with a short timeout still gets an answer when GitHub is slow.
const stateCheckBudget = 3 * time.Second

// closedPRs maps each URL whose PR is no longer open to a skip reason ("pr
// merged" or "pr closed"). It checks the PRs in parallel within
// stateCheckBudget. A PR whose state cannot be read counts as open: a GitHub
// hiccup must not drop work.
func closedPRs(ctx context.Context, github gh.Client, urls []string) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, stateCheckBudget)
	defer cancel()
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		gone = map[string]string{}
		seen = map[string]bool{}
	)
	for _, url := range urls {
		if seen[url] {
			continue
		}
		seen[url] = true
		wg.Go(func() {
			state, err := github.PRState(ctx, url)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				log.Printf("assuming %s is open: %v", url, err)
			case state != "OPEN":
				gone[url] = "pr " + strings.ToLower(state)
			}
		})
	}
	wg.Wait()
	return gone
}

// skipClosed skips the open requests whose PR is in gone.
func skipClosed(store *ledger.Store, gone map[string]string, now time.Time) {
	for _, r := range store.Requests {
		if reason := gone[r.PRURL]; reason != "" && r.Open() {
			r.Skip(reason, now)
		}
	}
}

// update locks the ledger for one load-change-save. It saves even when change
// returns an error, because a tick that fails part way still records what it
// did.
func update(dir string, change func(*ledger.Store) error) error {
	return locked(dir, true, change)
}

// updateIfFree is update that does nothing when another process holds the
// ledger.
func updateIfFree(dir string, change func(*ledger.Store) error) error {
	if err := locked(dir, false, change); err != nil && !errors.Is(err, ledger.ErrBusy) {
		return err
	}
	return nil
}

func locked(dir string, wait bool, change func(*ledger.Store) error) error {
	file, err := ledger.Open(dir, wait)
	if err != nil {
		return fmt.Errorf("opening ledger: %w", err)
	}
	defer file.Close()
	store, err := file.Load()
	if err != nil {
		return fmt.Errorf("loading ledger: %w", err)
	}
	changeErr := change(store)
	if err := file.Save(store); err != nil {
		return fmt.Errorf("saving ledger: %w", err)
	}
	return changeErr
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
func pending(stdout io.Writer, cfg config.Config, store *ledger.Store) error {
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
		fmt.Fprintf(stdout, "pr-loop: %d requests, %d new desk questions\n", requests, questions)
	}
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
