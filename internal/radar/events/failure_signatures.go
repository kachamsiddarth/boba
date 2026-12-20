package events

import (
	"encoding/json"
	"io/fs"
	"regexp"
	"slices"
	"strings"
)

type failureDiagnostic struct {
	Kind, Package, Test, File, Line, Column, Message string
}

var (
	compilerPackage    = regexp.MustCompile(`^# ([[:alnum:]_.~+/-]+)( \[([[:alnum:]_.~+/-]+)\.test\])?$`)
	testPackage        = regexp.MustCompile(`^FAIL[ \t]+([[:alnum:]_.~+/-]+)[ \t]+[0-9]+(?:\.[0-9]+)?s$`)
	failedTest         = regexp.MustCompile(`^--- FAIL: (Test[[:alnum:]_]+(?:/[[:alnum:]_.#-]+)*) \([0-9]+(?:\.[0-9]+)?s\)$`)
	sourceDiagnostic   = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:]+\.go):([1-9][0-9]*):(?:([1-9][0-9]*):)?[ \t]+(.+)$`)
	compilerMessage    = regexp.MustCompile(`^(?:undefined: [[:alpha:]_][[:alnum:]_.]*|(?:cannot use|cannot convert|cannot refer to|invalid operation:|syntax error:|not enough arguments in call to|too many arguments in call to) \S.*|missing return(?: statement)?|no new variables on left side of :=)$`)
	assertionMessage   = regexp.MustCompile(`^(?:got\s+\S.+\bwant\s+\S|expected\s+\S.+\bgot\s+\S)`)
	volatileDiagnostic = regexp.MustCompile(`(?i)(?:[/\\](?:tmp|temp|go-build[0-9]+)[/\\]|/var/folders/|\b[0-9]{4}-[0-9]{2}-[0-9]{2}[ T][0-9]{2}:[0-9]{2})`)
)

const maxFailureDiagnostics = 16

// failureSignatures accepts a small set of Go diagnostics with a source
// location and package. Partial streams and uncertain attribution are ineligible.
func failureSignatures(stdout, stderr []byte) (all, compilers []string) {
	scrub := newCaptureRedactor(nil, "", "")
	stdoutText, stderrText := scrub.text(string(stdout)), scrub.text(string(stderr))
	packages := map[string]bool{}
	for line := range strings.SplitSeq(stdoutText, "\n") {
		if match := testPackage.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			packages[match[1]] = true
		}
	}
	testPkg := ""
	if len(packages) == 1 {
		for name := range packages {
			testPkg = name
		}
	}

	for _, stream := range []string{stdoutText, stderrText} {
		diagnostics, ok := parseFailureDiagnostics(stream, testPkg)
		if !ok || len(all)+len(diagnostics) > maxFailureDiagnostics {
			return nil, nil
		}
		for _, d := range diagnostics {
			data, _ := json.Marshal(d)
			signature := digest("boba-go-failure-v1\n" + string(data))
			all = append(all, signature)
			if d.Kind == "compiler" {
				compilers = append(compilers, signature)
			}
		}
	}
	slices.Sort(all)
	slices.Sort(compilers)
	return slices.Compact(all), slices.Compact(compilers)
}

func parseFailureDiagnostics(stream, testPkg string) ([]failureDiagnostic, bool) {
	compilerPkg, test := "", ""
	tests := map[string]bool{}
	var diagnostics []failureDiagnostic
	for raw := range strings.SplitSeq(stream, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "panic:"), strings.HasPrefix(line, "fatal error:"),
			strings.HasSuffix(line, "[setup failed]"):
			return nil, false
		case compilerPkg != "" && (strings.HasPrefix(line, "have (") || strings.HasPrefix(line, "want (")):
			return nil, false
		case strings.HasPrefix(line, "# "):
			test, compilerPkg = "", ""
			if parts := compilerPackage.FindStringSubmatch(line); parts != nil && parts[1] != "command-line-arguments" {
				compilerPkg = parts[1] + parts[2]
			}
			continue
		case strings.HasPrefix(line, "--- FAIL:"):
			parts := failedTest.FindStringSubmatch(line)
			if parts == nil || testPkg == "" || len(tests) >= maxFailureDiagnostics {
				return nil, false
			}
			compilerPkg, test = "", parts[1]
			tests[test] = false
			continue
		case strings.HasPrefix(line, "FAIL") || strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "?\t"):
			compilerPkg, test = "", ""
			continue
		}

		match := sourceDiagnostic.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		file := strings.TrimPrefix(strings.ReplaceAll(match[1], "\\", "/"), "./")
		message := match[4]
		if !fs.ValidPath(file) || len(line) > 1024 || strings.Contains(file, ":") ||
			strings.Contains(line, redacted) || volatileDiagnostic.MatchString(line) {
			return nil, false
		}
		d := failureDiagnostic{File: file, Line: match[2], Column: match[3], Message: message}
		switch {
		case compilerPkg != "" && d.Column != "" && compilerMessage.MatchString(message):
			d.Kind, d.Package = "compiler", compilerPkg
		case test != "" && d.Column == "" && assertionMessage.MatchString(message):
			d.Kind, d.Package, d.Test = "assertion", testPkg, test
			tests[test] = true
		default:
			// A source diagnostic with uncertain attribution or meaning could
			// materially distinguish two otherwise matching failure excerpts.
			return nil, false
		}
		diagnostics = append(diagnostics, d)
		if len(diagnostics) > maxFailureDiagnostics {
			return nil, false
		}
	}
	for _, hasDiagnostic := range tests {
		if !hasDiagnostic {
			return nil, false
		}
	}
	return diagnostics, true
}
