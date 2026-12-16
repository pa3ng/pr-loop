package config

import (
	"testing"
	"time"
)

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Nudges.After != 4*time.Hour || cfg.Nudges.Gap != 72*time.Hour {
		t.Fatalf("durations = %s, %s; want 4h, 72h", cfg.Nudges.After, cfg.Nudges.Gap)
	}
	if len(cfg.ReviewBotAuthors) != 1 || cfg.ReviewBotAuthors[0] != "example-pipeline" {
		t.Fatalf("reviewBotAuthors = %v, want [example-pipeline]", cfg.ReviewBotAuthors)
	}
	chicagoTuesday9am := time.Date(2026, 11, 17, 15, 0, 0, 0, time.UTC)
	if !cfg.Nudges.WorkingHours.Contains(chicagoTuesday9am) || cfg.Nudges.WorkingHours.Contains(chicagoTuesday9am.Add(-time.Minute)) {
		t.Fatal("working hours do not start at 09:00 America/Chicago")
	}
}

func TestRejectsUnbuiltTrustLevel(t *testing.T) {
	cfg := Default()
	cfg.Me = "pa3ng"
	cfg.Reviews.Level = "L2"
	if err := cfg.validate(); err == nil {
		t.Fatal("accepted reviews.level L2, which is not built")
	}
}
