// Package ledger is the loop's memory: which actions it already took (so it
// never acts twice on the same commit), the requests it handed to firstmate,
// and the numbered questions on the captain's desk. It is one JSON file.
// Writers take a file lock for a short load-modify-save so a launchd tick and
// a CLI answer never interleave; readers skip the lock, which is safe because
// every save replaces the file with a rename.
package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Request is work handed to firstmate, which spawns a crewmate for it.
type Request struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // rebase, fix-ci, replies, review, captain-note
	PRURL     string    `json:"prUrl"`
	Repo      string    `json:"repo"`
	Head      string    `json:"head"`
	Branch    string    `json:"branch,omitempty"`  // PR head branch; empty in entries written before it was recorded
	Session   string    `json:"session,omitempty"` // builder session to resume, empty for a cold start
	Task      string    `json:"task,omitempty"`    // builder's firstmate task ID
	Risk      string    `json:"risk,omitempty"`
	Brief     string    `json:"brief"` // ready-to-use task text for the crewmate brief
	CreatedAt time.Time `json:"createdAt"`
	// ClaimedBy is the firstmate task ID working the request.
	ClaimedBy  string    `json:"claimedBy,omitempty"`
	ClaimedAt  time.Time `json:"claimedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Skipped    string    `json:"skipped,omitempty"` // why firstmate declined it
	SkippedAt  time.Time `json:"skippedAt,omitzero"`
}

// Skip retires the request without work, saying why.
func (r *Request) Skip(reason string, now time.Time) { r.Skipped, r.SkippedAt = reason, now }

// Open reports whether firstmate still owes this request a claim.
func (r *Request) Open() bool { return r.ClaimedBy == "" && r.Skipped == "" }

// InFlight reports whether a crewmate may still be working the request, so no
// second request for the same PR should start. A push (new head) ends it.
func (r *Request) InFlight(head string, now time.Time) bool {
	if r.Skipped != "" || !r.FinishedAt.IsZero() || r.Head != head {
		return false
	}
	return r.Open() || now.Sub(r.ClaimedAt) < 6*time.Hour
}

// Question is a numbered decision on the captain's desk.
type Question struct {
	Number   int       `json:"number"`
	Kind     string    `json:"kind"` // merge, fix-cap, nudge
	PRURL    string    `json:"prUrl"`
	Head     string    `json:"head"`
	Branch   string    `json:"branch,omitempty"` // PR head branch; empty in entries written before it was recorded
	Text     string    `json:"text"`
	Options  []string  `json:"options"`
	AskedAt  time.Time `json:"askedAt"`
	Answer   *Answer   `json:"answer,omitempty"`
	Applied  bool      `json:"applied,omitempty"`
	Closed   string    `json:"closed,omitempty"` // why it no longer needs an answer
	Notified bool      `json:"notified,omitempty"`
}

// Answer is the captain's reply. A note wins over the number.
type Answer struct {
	Choice int       `json:"choice"`
	Note   string    `json:"note,omitempty"`
	At     time.Time `json:"at"`
}

// Pending reports whether the question still waits for the captain.
func (q *Question) Pending() bool { return q.Answer == nil && q.Closed == "" }

// PRMemory is what the loop remembers about one PR.
type PRMemory struct {
	FixesSent    int         `json:"fixesSent,omitempty"`
	ExtraFixes   int         `json:"extraFixes,omitempty"` // granted by the captain past the cap
	MuteFixes    bool        `json:"muteFixes,omitempty"`
	Nudges       []time.Time `json:"nudges,omitempty"`
	ExtraNudges  int         `json:"extraNudges,omitempty"`
	MuteNudges   bool        `json:"muteNudges,omitempty"`
	HeldHead     string      `json:"heldHead,omitempty"` // captain said hold at this head
	Note         string      `json:"note,omitempty"`     // last outcome worth showing on the desk
	LastError    string      `json:"lastError,omitempty"`
	LastErrorAt  time.Time   `json:"lastErrorAt,omitzero"`
	MergeQueued  string      `json:"mergeQueued,omitempty"` // head at which auto-merge was enabled
	ReviewedHead string      `json:"reviewedHead,omitempty"`
	LastSeen     time.Time   `json:"lastSeen,omitzero"`
}

// Store is the whole ledger file.
type Store struct {
	// Actions maps an action key (pr|kind|fingerprint) to when it happened.
	Actions        map[string]time.Time `json:"actions"`
	PRs            map[string]*PRMemory `json:"prs"`
	Requests       []*Request           `json:"requests"`
	Questions      []*Question          `json:"questions"`
	NextQuestion   int                  `json:"nextQuestion"`
	NextRequest    int                  `json:"nextRequest"`
	TemplateCursor map[string]int       `json:"templateCursor"`
}

func newStore() *Store {
	return &Store{
		Actions: map[string]time.Time{}, PRs: map[string]*PRMemory{},
		NextQuestion: 1, NextRequest: 1, TemplateCursor: map[string]int{},
	}
}

// Key builds an action key.
func Key(prURL, kind, fingerprint string) string { return prURL + "|" + kind + "|" + fingerprint }

// Done reports whether the action already happened.
func (s *Store) Done(key string) bool { _, ok := s.Actions[key]; return ok }

// Record marks an action done.
func (s *Store) Record(key string, at time.Time) { s.Actions[key] = at }

// PR returns the memory for a PR, creating it.
func (s *Store) PR(url string) *PRMemory {
	m, ok := s.PRs[url]
	if !ok {
		m = &PRMemory{}
		s.PRs[url] = m
	}
	return m
}

// InFlightRequest returns a request a crewmate may still be working for the PR.
func (s *Store) InFlightRequest(prURL, head string, now time.Time) *Request {
	for _, r := range s.Requests {
		if r.PRURL == prURL && r.InFlight(head, now) {
			return r
		}
	}
	return nil
}

// AddRequest stores a new request and returns it with its ID.
func (s *Store) AddRequest(r Request) *Request {
	r.ID = fmt.Sprintf("r%d", s.NextRequest)
	s.NextRequest++
	s.Requests = append(s.Requests, &r)
	return &r
}

// Request finds a request by ID.
func (s *Store) Request(id string) (*Request, error) {
	for _, r := range s.Requests {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, fmt.Errorf("no request %s", id)
}

// PendingQuestion returns the PR's unanswered question of a kind.
func (s *Store) PendingQuestion(prURL, kind string) *Question {
	for _, q := range s.Questions {
		if q.PRURL == prURL && q.Kind == kind && q.Pending() {
			return q
		}
	}
	return nil
}

// Ask puts a numbered question on the desk.
func (s *Store) Ask(q Question) *Question {
	q.Number = s.NextQuestion
	s.NextQuestion++
	s.Questions = append(s.Questions, &q)
	return &q
}

// Question finds a question by number.
func (s *Store) Question(n int) (*Question, error) {
	for _, q := range s.Questions {
		if q.Number == n {
			return q, nil
		}
	}
	return nil, fmt.Errorf("no question %d", n)
}

// NextTemplate returns the next template index for a nudge kind, rotating so
// consecutive nudges never reuse the same wording.
func (s *Store) NextTemplate(kind string, count int) int {
	i := s.TemplateCursor[kind] % count
	s.TemplateCursor[kind] = i + 1
	return i
}

// forgetAfter is how long a PR must be missing from snapshots before the
// loop forgets it. One empty or partial GitHub search must not wipe the
// ledger, or the loop would repeat actions once the PR reappears.
const forgetAfter = time.Hour

// Prune forgets PRs that have been gone from snapshots for forgetAfter, and
// drops finished requests and questions after a week.
func (s *Store) Prune(open map[string]bool, now time.Time) {
	gone := map[string]bool{}
	for url := range open {
		s.PR(url).LastSeen = now
	}
	for url, mem := range s.PRs {
		if !open[url] && now.Sub(mem.LastSeen) >= forgetAfter {
			gone[url] = true
			delete(s.PRs, url)
		}
	}
	isGone := func(url string) bool { _, known := s.PRs[url]; return gone[url] || !known }
	prOf := func(key string) string { url, _, _ := strings.Cut(key, "|"); return url }
	for key := range s.Actions {
		if isGone(prOf(key)) {
			delete(s.Actions, key)
		}
	}
	const keep = 7 * 24 * time.Hour
	var requests []*Request
	for _, r := range s.Requests {
		if r.Open() && isGone(r.PRURL) {
			r.Skip("PR is no longer open", now)
		}
		if r.Open() || now.Sub(r.CreatedAt) < keep {
			requests = append(requests, r)
		}
	}
	s.Requests = requests
	var questions []*Question
	for _, q := range s.Questions {
		if q.Pending() && isGone(q.PRURL) {
			q.Closed = "PR is no longer open"
		}
		if q.Pending() || now.Sub(q.AskedAt) < keep {
			questions = append(questions, q)
		}
	}
	s.Questions = questions
}

// File is a ledger on disk.
type File struct {
	dir  string
	lock *os.File
}

// Open locks the ledger in dir. With wait false it fails fast when another
// process holds the lock, which is what a periodic tick wants.
func Open(dir string, wait bool) (*File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating ledger dir: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening ledger lock: %w", err)
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(lock.Fd()), how); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("locking ledger: %w", err)
	}
	return &File{dir: dir, lock: lock}, nil
}

// ErrBusy means another pr-loop process holds the ledger.
var ErrBusy = errors.New("ledger is locked by another pr-loop process")

// Close releases the lock.
func (f *File) Close() error {
	if err := f.lock.Close(); err != nil {
		return fmt.Errorf("closing ledger lock: %w", err)
	}
	return nil
}

func (f *File) path() string { return ledgerPath(f.dir) }

func ledgerPath(dir string) string { return filepath.Join(dir, "ledger.json") }

// Load reads the store, or returns an empty one on first run.
func (f *File) Load() (*Store, error) { return load(f.path()) }

// Read returns the store in dir without taking the lock, for commands that
// only look. It never waits on a tick and never sees a half-written file,
// because saves rename a complete temp file into place.
func Read(dir string) (*Store, error) { return load(ledgerPath(dir)) }

func load(path string) (*Store, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return newStore(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading ledger: %w", err)
	}
	s := newStore()
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, fmt.Errorf("decoding ledger: %w", err)
	}
	return s, nil
}

// Save writes the store atomically.
func (f *File) Save(s *Store) error {
	sort.Slice(s.Questions, func(i, j int) bool { return s.Questions[i].Number < s.Questions[j].Number })
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding ledger: %w", err)
	}
	return WriteAtomic(f.path(), raw)
}

// WriteAtomic writes a file through a temp file and rename, so a reader sees
// either the old content or the new, never part of it.
func WriteAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file for %s: %w", path, err)
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("renaming %s: %w", tmp, err)
	}
	return nil
}
