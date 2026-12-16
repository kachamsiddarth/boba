package conversation

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

const replacement = "[REDACTED]"

var (
	privateKey      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	token           = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]+|github_pat_[A-Za-z0-9_]+|gsk_[A-Za-z0-9_]+|sk-(?:proj-)?[A-Za-z0-9_-]{8,}|AKIA[A-Z0-9]{16})\b`)
	authorization   = regexp.MustCompile(`(?i)\b((?:bearer|basic)[ \t]+)[A-Za-z0-9._~+/=-]+`)
	credentialField = regexp.MustCompile(`(?i)(\b` + credentialName + `["']?[ \t]*[:=][ \t]*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^,\r\n}\]]+)`)
	credentialKey   = regexp.MustCompile(`(?i)^` + credentialName + `$`)
	urlCredentials  = regexp.MustCompile(`(?i)(://)[^\s/@]+:[^\s/@]+\x40`)
)

const credentialName = `(?:[a-z0-9_-]*[-_])?(?:api[-_ ]?key|access[-_ ]?token|refresh[-_ ]?token|client[-_ ]?secret|private[-_ ]?key|password|passwd|authorization|cookie|session[-_ ]?token|secret|token)`

type redactor struct{ known *strings.Replacer }

func newRedactor(secrets []string) redactor {
	var values []string
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		values = append(values, secret)
		encoded, _ := json.Marshal(secret)
		values = append(values, string(encoded[1:len(encoded)-1]))
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	pairs := make([]string, 0, len(values)*2)
	for _, value := range values {
		pairs = append(pairs, value, replacement)
	}
	return redactor{strings.NewReplacer(pairs...)}
}

func (r redactor) text(value string) string {
	value = r.known.Replace(value)
	value = privateKey.ReplaceAllString(value, replacement)
	value = credentialField.ReplaceAllString(value, "$1"+replacement)
	value = authorization.ReplaceAllString(value, "$1"+replacement)
	value = urlCredentials.ReplaceAllString(value, "$1"+replacement+"@")
	value = token.ReplaceAllString(value, replacement)
	return value
}

func (r redactor) json(raw []byte) (string, bool) {
	if !json.Valid(raw) {
		return "", false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return "", false
	}
	encoded, err := json.MarshalIndent(r.jsonValue(value), "", "  ")
	return string(encoded), err == nil
}

func (r redactor) jsonValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		sanitized := make(map[string]any, len(value))
		for key, child := range value {
			if credentialKey.MatchString(key) {
				child = replacement
			} else {
				child = r.jsonValue(child)
			}
			sanitized[r.text(key)] = child
		}
		return sanitized
	case []any:
		for i, child := range value {
			value[i] = r.jsonValue(child)
		}
		return value
	case string:
		return r.text(value)
	case json.Number:
		if r.known.Replace(string(value)) != string(value) {
			return replacement
		}
	}
	return value
}
