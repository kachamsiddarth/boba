package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"boba/internal/permissions"
)

func TestPermissionYAML(t *testing.T) {
	for _, tc := range []struct {
		name, yaml       string
		present, wantErr bool
	}{
		{"omitted", "logging: {level: debug}", false, false},
		{"empty", "permissions: {}", true, false},
		{"bare", "permissions:", true, false},
		{"null", "permissions: null", true, false},
		{"explicit", "permissions:\n  default: deny\n  tools:\n    calculator: allow\n    read_file: require_approval\n    git_log: deny", true, false},
		{"invalid default", "permissions: {default: allow}", false, true},
		{"empty default", "permissions: {default: ''}", false, true},
		{"invalid rule", "permissions: {tools: {calculator: private-value}}", false, true},
		{"wildcard", "permissions: {tools: {'*': allow}}", false, true},
		{"unknown field", "permissions: {private-value: allow}", false, true},
		{"duplicate rule", "permissions:\n  tools:\n    calculator: allow\n    calculator: deny", false, true},
		{"duplicate section", "permissions: {}\npermissions: {}", false, true},
		{"malformed", "permissions: [private-value", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "boba.yaml")
			if err := os.WriteFile(file, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(file, nil, "")
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil {
				if strings.Contains(err.Error(), "private-value") {
					t.Fatal("configuration value leaked")
				}
				return
			}
			if (cfg.Permissions != nil) != tc.present {
				t.Fatal("permissions section presence was lost")
			}
			if tc.name == "explicit" && (cfg.Permissions.Tools["calculator"] != permissions.Allow || cfg.Permissions.Tools["read_file"] != permissions.RequireApproval || cfg.Permissions.Tools["git_log"] != permissions.Deny) {
				t.Fatal("rules not loaded")
			}
		})
	}
}
