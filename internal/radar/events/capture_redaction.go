package events

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const redacted = "[REDACTED]"

var (
	terminalEscape   = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)
	credentialHeader = regexp.MustCompile(`(?im)(\b(?:authorization|proxy-authorization|cookie|set-cookie)["']?[ \t]*:[ \t]*)[^\r\n]*(?:\r?\n[ \t]+[^\r\n]*)*`)
	credentialField  = regexp.MustCompile(`(?i)(\b(?:[a-z0-9_-]*[-_])?(?:api[-_]?key|client[-_]?secret|password|passwd|(?:access|refresh)[-_]?token|token|secret|private[-_]?key|auth)["']?[ \t]*[:=][ \t]*)(?:"(?:\\[^\r\n]|[^"\\\r\n])*\\?"?|'(?:\\[^\r\n]|[^'\\\r\n])*\\?'?|[^\s,;&"'}]+)`)
	bearerToken      = regexp.MustCompile(`(?i)(\bBearer[ \t]+)[A-Za-z0-9._~+/\-=]+`)
	credentialURL    = regexp.MustCompile(`([a-z][a-z0-9+.-]*://)[^\s/@]+:[^\s/@]+@`)
	knownToken       = regexp.MustCompile(`(?i)\b(?:gh[pousr]_[a-z0-9_]{8,}|github_pat_[a-z0-9_]{8,}|gsk_[a-z0-9_]{8,}|sk-(?:proj-)?[a-z0-9_-]{12,}|AKIA[A-Z0-9]{16}|xox[baprs]-[a-z0-9-]{8,}|eyJ[a-z0-9_-]{4,}\.[a-z0-9_-]{4,}\.[a-z0-9_-]{4,})\b`)
	privateKey       = regexp.MustCompile(`(?is)-----BEGIN [^-\r\n]*PRIVATE KEY-----.*?(?:-----END [^-\r\n]*PRIVATE KEY-----|\z)`)
)

type captureRedactor struct{ literals *strings.Replacer }

func credentialName(name string) bool {
	name = strings.NewReplacer("-", "", "_", "", ".", "").Replace(strings.ToUpper(name))
	if name == "AUTH" || name == "KEY" || name == "AUTHORIZATION" || name == "COOKIE" {
		return true
	}
	for _, part := range []string{"APIKEY", "TOKEN", "PASSWORD", "PASSWD", "SECRET", "PRIVATEKEY", "CREDENTIAL", "ACCESSKEY", "SSHKEY", "SIGNINGKEY", "ENCRYPTIONKEY"} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

func newCaptureRedactor(environment []string, providerKeyEnv string, providerKeys ...string) captureRedactor {
	values := map[string]bool{}
	add := func(s string) {
		if s != "" {
			quoted, _ := json.Marshal(s)
			values[s] = true
			values[plainCaptureText(s)] = true
			values[string(quoted[1:len(quoted)-1])] = true
		}
	}
	for _, key := range providerKeys {
		add(key)
	}
	for _, item := range environment {
		name, value, ok := strings.Cut(item, "=")
		if ok && (credentialName(name) || strings.EqualFold(name, providerKeyEnv)) {
			add(value)
		}
	}
	delete(values, "")
	var secrets []string
	for value := range values {
		secrets = append(secrets, value)
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, value := range secrets {
		pairs = append(pairs, value, redacted)
	}
	return captureRedactor{strings.NewReplacer(pairs...)}
}

func plainCaptureText(value string) string {
	value = terminalEscape.ReplaceAllString(strings.ToValidUTF8(value, "\uFFFD"), "")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return -1
		}
		return r
	}, value)
}

func (r captureRedactor) text(value string) string {
	value = r.literals.Replace(value)
	value = r.literals.Replace(plainCaptureText(value))
	value = credentialHeader.ReplaceAllString(value, "$1"+redacted)
	value = credentialField.ReplaceAllString(value, "$1"+redacted)
	value = bearerToken.ReplaceAllString(value, "$1"+redacted)
	value = credentialURL.ReplaceAllString(value, "$1"+redacted+"@")
	value = privateKey.ReplaceAllString(value, redacted)
	return knownToken.ReplaceAllString(value, redacted)
}

func (r captureRedactor) arguments(args []string) []string {
	result := make([]string, len(args))
	hideNext := false
	for i, arg := range args {
		if hideNext {
			result[i], hideNext = redacted, false
			continue
		}
		name, _, assigned := strings.Cut(arg, "=")
		// Recognize credential switches and KEY=value arguments separately
		// from the text rules so the original argv boundaries are preserved.
		if (strings.HasPrefix(arg, "-") || assigned) && credentialName(strings.TrimLeft(name, "-")) {
			if assigned {
				result[i] = r.text(name) + "=" + redacted
			} else {
				result[i], hideNext = r.text(arg), true
			}
			continue
		}
		if arg == "-H" || arg == "--header" {
			result[i], hideNext = arg, true
			continue
		}
		result[i] = r.text(arg)
	}
	return result
}
