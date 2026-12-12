package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"unicode/utf8"
)

const maxDotEnvBytes = 1 << 20

// LoadDotEnv returns a process-first lookup backed by an optional dotenv file.
// It does not export any values into the process environment.
func LoadDotEnv(path string, lookup func(string) (string, bool)) (func(string) string, error) {
	values, err := readDotEnv(path)
	if err != nil {
		return nil, err
	}
	return func(name string) string {
		if lookup != nil {
			if value, present := lookup(name); present {
				return value
			}
		}
		return values[envKey(name)]
	}, nil
}

func envKey(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

func readDotEnv(path string) (map[string]string, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("could not access .env")
	}
	if !info.Mode().IsRegular() || info.Size() > maxDotEnvBytes {
		return nil, errors.New(".env must be a regular file no larger than 1 MiB")
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, errors.New("could not open .env")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, errors.New(".env changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxDotEnvBytes+1))
	if err != nil {
		return nil, errors.New("could not read .env")
	}
	if len(data) > maxDotEnvBytes {
		return nil, errors.New(".env exceeds 1 MiB")
	}

	values := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})))
	scanner.Buffer(nil, maxDotEnvBytes+1)
	for line := 1; scanner.Scan(); line++ {
		text := scanner.Text()
		if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return nil, fmt.Errorf(".env line %d: expected UTF-8 text without NUL bytes", line)
		}
		text = strings.TrimSpace(text)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		key, raw, ok := strings.Cut(text, "=")
		key = strings.TrimSpace(key)
		if !ok || !validEnvName(key) {
			return nil, fmt.Errorf(".env line %d: expected NAME=value", line)
		}
		value, ok := literalValue(raw)
		if !ok {
			return nil, fmt.Errorf(".env line %d: invalid quoted value", line)
		}
		values[envKey(key)] = value
	}
	if scanner.Err() != nil {
		return nil, errors.New("could not parse .env")
	}
	return values, nil
}

func literalValue(raw string) (string, bool) {
	value := strings.TrimLeft(raw, " \t")
	if value == "" {
		return "", true
	}
	if value[0] == '\'' || value[0] == '"' {
		content, rest, found := strings.Cut(value[1:], value[:1])
		trimmed := strings.TrimSpace(rest)
		return content, found && (trimmed == "" || (len(trimmed) < len(rest) && strings.HasPrefix(trimmed, "#")))
	}
	for i, ch := range value {
		if ch == '#' && ((i == 0 && len(raw) > len(value)) || (i > 0 && (value[i-1] == ' ' || value[i-1] == '\t'))) {
			return strings.TrimSpace(value[:i]), true
		}
	}
	return strings.TrimSpace(value), true
}
