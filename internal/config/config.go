// Package config loads the pr-loop YAML config.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Mode decides whether the loop acts or only reports.
type Mode string

const (
	// ModeObserve classifies PRs and writes the desk, but makes no GitHub
	// writes and sends nothing to firstmate.
	ModeObserve Mode = "observe"
	// ModeAct does everything.
	ModeAct Mode = "act"
)

// Config is the whole file.
type Config struct {
	Mode   Mode     `yaml:"mode"`
	Me     string   `yaml:"me"`     // the captain's GitHub login
	Orgs   []string `yaml:"orgs"`   // limit the snapshot to these orgs
	FMHome string   `yaml:"fmHome"` // firstmate home; state and desk live under it
	Bots   []string `yaml:"bots"`   // extra bot logins, beyond GitHub's own Bot type
	// ReviewBotAuthors are bot logins whose PRs are still reviewed; an
	// optional leading "app/" is ignored. Only the author check changes.
	ReviewBotAuthors []string `yaml:"reviewBotAuthors"`
	// IgnoreChecks are regexps of check names whose failures never count as
	// red CI (known-broken checks unrelated to the diff).
	IgnoreChecks []string `yaml:"ignoreChecks"`
	Fixes        Fixes    `yaml:"fixes"`
	Nudges       Nudges   `yaml:"nudges"`
	Reviews      Reviews  `yaml:"reviews"`
	// Infinitary is the full path of infinitary-axi; set, act mode notes each
	// open request and pending question in the Infinitary command's inbox.
	Infinitary string `yaml:"infinitary"`

	ignore []*regexp.Regexp
}

// Fixes controls routing CI failures, conflicts and review comments to builders.
type Fixes struct {
	Enabled bool `yaml:"enabled"`
	// RerunBeforeFix re-runs failed Actions jobs once per head commit before
	// sending a fix, since many failures are flakes.
	RerunBeforeFix bool `yaml:"rerunBeforeFix"`
	// MaxPerPR caps automatic fix requests per PR; past it the loop asks the captain.
	MaxPerPR int `yaml:"maxPerPR"`
	// RequireTrace routes fixes only for PRs with an agent-trace footer, so
	// PRs opened before the loop existed are left alone.
	RequireTrace bool `yaml:"requireTrace"`
}

// Nudges controls reviewer reminders on the captain's PRs.
type Nudges struct {
	Enabled bool          `yaml:"enabled"`
	After   time.Duration `yaml:"after"`   // wait this long for a human review
	Gap     time.Duration `yaml:"gap"`     // minimum time between nudges on one PR
	MaxAuto int           `yaml:"maxAuto"` // nudges per PR before asking the captain
	// TagTeams lets a nudge tag a requested team; off by default because it pings everyone on it.
	TagTeams     bool         `yaml:"tagTeams"`
	WorkingHours WorkingHours `yaml:"workingHours"`
	FirstLook    []string     `yaml:"firstLook"` // templates; {who} becomes the @-mentions
	LookAgain    []string     `yaml:"lookAgain"`
}

// WorkingHours is when nudges may go out.
type WorkingHours struct {
	TimeZone string `yaml:"timeZone"`
	Start    int    `yaml:"start"` // hour, inclusive
	End      int    `yaml:"end"`   // hour, exclusive
	Weekdays bool   `yaml:"weekdaysOnly"`

	loc *time.Location
}

// Reviews controls the reviewer agent for other people's PRs.
type Reviews struct {
	Enabled bool `yaml:"enabled"`
	// Level is the trust ladder rung. Only L0 (review locally, post nothing) exists today.
	Level string `yaml:"level"`
	// SkipRepos (owner/name) never get agent reviews.
	SkipRepos []string `yaml:"skipRepos"`
	// MaxPerTick caps new review requests per tick, so a backlog arrives gradually.
	MaxPerTick int `yaml:"maxPerTick"`
	// ReviewedWithinDays bounds which PRs the captain already reviewed are
	// watched for new commits.
	ReviewedWithinDays int `yaml:"reviewedWithinDays"`
}

// Default returns the config used for any field the file leaves out.
func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{
		Mode:   ModeObserve,
		FMHome: filepath.Join(home, "github.com", "pa3ng", "firstmate"),
		Fixes:  Fixes{Enabled: true, RerunBeforeFix: true, MaxPerPR: 3, RequireTrace: true},
		Nudges: Nudges{
			Enabled: true, After: 4 * time.Hour, Gap: 72 * time.Hour, MaxAuto: 2,
			WorkingHours: WorkingHours{TimeZone: "Local", Start: 9, End: 17, Weekdays: true},
			FirstLook: []string{
				"{who} when you get a chance, could you take a look at this one?",
				"{who} mind giving this a look when you have a minute?",
				"{who} this one's ready for eyes whenever you're free",
				"{who} any chance you could review this today?",
			},
			LookAgain: []string{
				"{who} addressed the comments, mind taking another look?",
				"{who} updated per your feedback, could you have another pass?",
				"{who} pushed changes for your comments, take another look when you can?",
			},
		},
		Reviews: Reviews{Enabled: true, Level: "L0", MaxPerTick: 2, ReviewedWithinDays: 14},
	}
}

// DefaultPath is ~/.config/pr-loop/config.yaml.
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "pr-loop", "config.yaml")
}

// Load reads path over the defaults and validates the result.
func Load(path string) (Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("reading config %s: %w", path, err)
	}
	if err == nil {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parsing config %s: %w", path, err)
		}
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if c.Mode != ModeObserve && c.Mode != ModeAct {
		return fmt.Errorf("mode must be observe or act, got %q", c.Mode)
	}
	if c.Me == "" {
		return errors.New("me (your GitHub login) is required")
	}
	if c.FMHome == "" {
		return errors.New("fmHome is required")
	}
	c.FMHome = expandHome(c.FMHome)
	for _, pattern := range c.IgnoreChecks {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("ignoreChecks %q: %w", pattern, err)
		}
		c.ignore = append(c.ignore, re)
	}
	if c.Fixes.MaxPerPR < 1 {
		return errors.New("fixes.maxPerPR must be at least 1")
	}
	n := &c.Nudges
	if n.After <= 0 || n.Gap <= 0 || n.MaxAuto < 1 {
		return errors.New("nudges.after and nudges.gap must be positive and nudges.maxAuto at least 1")
	}
	if len(n.FirstLook) == 0 || len(n.LookAgain) == 0 {
		return errors.New("nudges.firstLook and nudges.lookAgain need at least one template each")
	}
	for _, tmpl := range append(append([]string{}, n.FirstLook...), n.LookAgain...) {
		if !strings.Contains(tmpl, "{who}") {
			return fmt.Errorf("nudge template %q has no {who}", tmpl)
		}
	}
	wh := &n.WorkingHours
	loc, err := time.LoadLocation(wh.TimeZone)
	if err != nil {
		return fmt.Errorf("nudges.workingHours.timeZone: %w", err)
	}
	wh.loc = loc
	if wh.Start < 0 || wh.End > 24 || wh.Start >= wh.End {
		return fmt.Errorf("nudges.workingHours needs 0 <= start < end <= 24, got %d-%d", wh.Start, wh.End)
	}
	if c.Reviews.MaxPerTick < 1 || c.Reviews.ReviewedWithinDays < 1 {
		return errors.New("reviews.maxPerTick and reviews.reviewedWithinDays must be at least 1")
	}
	if c.Reviews.Level != "L0" {
		return fmt.Errorf("reviews.level %q is not built yet; only L0 (review locally, post nothing) exists", c.Reviews.Level)
	}
	return nil
}

// IgnoredCheck reports whether a check's failures should not count as red CI.
func (c Config) IgnoredCheck(name string) bool {
	for _, re := range c.ignore {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// Contains reports whether t falls inside working hours.
func (wh WorkingHours) Contains(t time.Time) bool {
	loc := wh.loc
	if loc == nil {
		loc = time.Local
	}
	local := t.In(loc)
	if wh.Weekdays && (local.Weekday() == time.Saturday || local.Weekday() == time.Sunday) {
		return false
	}
	return local.Hour() >= wh.Start && local.Hour() < wh.End
}

func expandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, rest)
	}
	return path
}
