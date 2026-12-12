// Package config loads the configuration supported by the current phase.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Logging Logging `yaml:"logging"`
}

type Logging struct {
	Level string `yaml:"level"`
}

func Default() Config {
	return Config{Logging: Logging{Level: "info"}}
}

// Load uses flag > environment > explicit YAML file > defaults precedence.
// No config files are discovered implicitly and no credentials are read.
func Load(path string, getenv func(string) string, logLevel string) (Config, error) {
	cfg := Default()
	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return Config{}, fmt.Errorf("open configuration: %w", err)
		}
		defer file.Close()
		decoder := yaml.NewDecoder(file)
		decoder.KnownFields(true)
		if err := decoder.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			// YAML errors can quote values. Keep file contents out of diagnostics.
			return Config{}, fmt.Errorf("invalid configuration: expected YAML with logging.level only")
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("invalid configuration: expected a single YAML document")
		}
	}
	if getenv != nil {
		if value := getenv("BOBA_LOG_LEVEL"); value != "" {
			cfg.Logging.Level = value
		}
	}
	if logLevel != "" {
		cfg.Logging.Level = logLevel
	}
	cfg.Logging.Level = strings.ToLower(cfg.Logging.Level)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "error":
		return nil
	default:
		return fmt.Errorf("invalid logging.level: use debug, info, warn, or error")
	}
}
