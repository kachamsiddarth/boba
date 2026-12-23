package config

import (
	"errors"
	"path/filepath"
	"time"
)

type Radar struct {
	EventsEnabled      bool     `yaml:"events_enabled"`
	AgentTracesEnabled bool     `yaml:"agent_traces_enabled,omitempty"`
	RepositoryRoots    []string `yaml:"repository_roots"`
	GitCollector       bool     `yaml:"git_collector"`
	ExecutionCollector bool     `yaml:"execution_collector"`
	PollInterval       string   `yaml:"poll_interval"`
	RetentionDays      int      `yaml:"retention_days"`
}

func defaultRadar() Radar {
	return Radar{GitCollector: true, ExecutionCollector: true, PollInterval: "30s", RetentionDays: 30}
}

func (r Radar) Interval() time.Duration {
	interval, _ := time.ParseDuration(r.PollInterval)
	return interval
}

func (r Radar) validate() error {
	if !r.EventsEnabled {
		if r.AgentTracesEnabled {
			return errors.New("radar.agent_traces_enabled requires radar.events_enabled")
		}
		return nil
	}
	if len(r.RepositoryRoots) == 0 || len(r.RepositoryRoots) > 8 {
		return errors.New("radar.repository_roots requires 1 to 8 absolute checkout paths")
	}
	for _, root := range r.RepositoryRoots {
		if !filepath.IsAbs(root) || filepath.Clean(root) == filepath.Dir(filepath.Clean(root)) {
			return errors.New("radar.repository_roots must contain absolute checkout paths below the filesystem root")
		}
	}
	if interval := r.Interval(); interval < 5*time.Second || interval > 10*time.Minute {
		return errors.New("radar.poll_interval must be between 5s and 10m")
	}
	if r.RetentionDays < 1 || r.RetentionDays > 180 {
		return errors.New("radar.retention_days must be between 1 and 180")
	}
	return nil
}
