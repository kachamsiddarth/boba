package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRadarConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boba.yaml")
	root := filepath.Join(t.TempDir(), "checkout")
	yaml := fmt.Sprintf("radar:\n  events_enabled: true\n  repository_roots: ['%s']\n", root)
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, nil, "")
	if err != nil || !cfg.Radar.EventsEnabled || !cfg.Radar.GitCollector || !cfg.Radar.ExecutionCollector ||
		cfg.Radar.Interval() != 30*time.Second || cfg.Radar.RetentionDays != 30 {
		t.Fatalf("%+v %v", cfg.Radar, err)
	}
	if err := os.WriteFile(path, []byte(yaml+"  poll_interval: 1ms\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, nil, ""); err == nil {
		t.Fatal("aggressive polling interval was accepted")
	}
}
