package customtools

import (
	"errors"
	"strings"
	"unicode"
)

// SplitArguments supports double-quoted TUI arguments. Backslashes are literal
// so Windows paths need no escaping. No shell expansion is performed.
func SplitArguments(s string) ([]string, error) {
	var args []string
	var word strings.Builder
	quoted, started := false, false
	for _, r := range s {
		switch {
		case r == '"':
			quoted, started = !quoted, true
		case unicode.IsSpace(r) && !quoted:
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quoted {
		return nil, errors.New("unclosed double quote")
	}
	if started {
		args = append(args, word.String())
	}
	return args, nil
}
