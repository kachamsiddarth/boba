package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeDotEnv(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDotEnvLiteralValues(t *testing.T) {
	path := writeDotEnv(t, "\ufeff# comment\r\n\r\n"+
		"BOBA_DOTENV_FIXTURE_TEST = first\r\nBOBA_DOTENV_FIXTURE_TEST=last\r\n"+
		"EMPTY=\r\nSINGLE=''\r\nDOUBLE=\"\"\r\n"+
		"QUOTED='  x # y = $OTHER  ' # comment\r\n"+
		"UNQUOTED=part#two # comment\r\nEMPTY_COMMENT= # comment\r\n"+
		"LITERAL=\"$UNDEFINED ${OTHER} $(echo hi) `echo hi` C:\\temp\"\r\n"+
		"MIXED_CASE=uppercase\r\nmixed_case=lowercase\r\n"+
		"EXTRA=one=two")
	get, err := LoadDotEnv(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"BOBA_DOTENV_FIXTURE_TEST": "last",
		"EMPTY":                    "", "SINGLE": "", "DOUBLE": "", "EMPTY_COMMENT": "",
		"QUOTED": "  x # y = $OTHER  ", "UNQUOTED": "part#two",
		"LITERAL":    "$UNDEFINED ${OTHER} $(echo hi) `echo hi` C:\\temp",
		"MIXED_CASE": "uppercase", "mixed_case": "lowercase", "EXTRA": "one=two",
	}
	if runtime.GOOS == "windows" {
		want["MIXED_CASE"] = "lowercase"
	}
	for name, value := range want {
		if got := get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func TestDotEnvProcessPrecedence(t *testing.T) {
	t.Setenv("BOBA_DOTENV_EXISTING_TEST", "process value")
	t.Setenv("BOBA_DOTENV_EMPTY_TEST", "")
	t.Setenv("BOBA_DOTENV_FALLBACK_TEST", "")
	if err := os.Unsetenv("BOBA_DOTENV_FALLBACK_TEST"); err != nil {
		t.Fatal(err)
	}
	get, err := LoadDotEnv(writeDotEnv(t, "BOBA_DOTENV_EXISTING_TEST=file\nBOBA_DOTENV_EMPTY_TEST=file\nBOBA_DOTENV_FALLBACK_TEST=file"), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"BOBA_DOTENV_EXISTING_TEST": "process value", "BOBA_DOTENV_EMPTY_TEST": "",
		"BOBA_DOTENV_FALLBACK_TEST": "file",
	} {
		if got := get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, set := os.LookupEnv("BOBA_DOTENV_FALLBACK_TEST"); set {
		t.Error("fallback value was exported into the process")
	}
}

func TestDotEnvMissingFile(t *testing.T) {
	t.Setenv("BOBA_DOTENV_MISSING_FILE_TEST", "process")
	get, err := LoadDotEnv(filepath.Join(t.TempDir(), ".env"), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	if got := get("BOBA_DOTENV_MISSING_FILE_TEST"); got != "process" {
		t.Errorf("missing file lookup = %q, want process", got)
	}
}

func TestDotEnvSafeErrors(t *testing.T) {
	for _, invalid := range []string{
		"secret-marker", "secret-marker=value", "KEY='secret-marker", `KEY="secret-marker"trailing`,
		"KEY=secret-marker\x00", "KEY=secret-marker\xff",
	} {
		path := writeDotEnv(t, "# heading\nOK=literal\n"+invalid)
		get, err := LoadDotEnv(path, nil)
		if get != nil || err == nil || !strings.Contains(err.Error(), ".env line 3:") || strings.Contains(err.Error(), "secret-marker") {
			t.Fatalf("expected a safe line 3 error, got %v", err)
		}
	}
	for _, path := range []string{t.TempDir(), writeDotEnv(t, strings.Repeat("x", maxDotEnvBytes+1))} {
		if get, err := LoadDotEnv(path, nil); get != nil || err == nil {
			t.Fatal("accepted a directory or oversized file")
		}
	}
}
