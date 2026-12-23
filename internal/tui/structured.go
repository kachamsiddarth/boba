package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// formatToolOutput formats JSON for display without changing the tool result.
// Keep numbers as literals and fall back to the original text for non-JSON.
func formatToolOutput(tool, raw string) string {
	if tool == "read_file" {
		return raw // Preserve source text and indentation, including JSON files.
	}
	if tool == "calculator" && raw != "" {
		return "Result  " + raw
	}
	if tool == "git_status" && !json.Valid([]byte(raw)) {
		return formatGitStatus(raw)
	}
	if !json.Valid([]byte(raw)) {
		return raw
	}
	var value any
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return raw
	}
	if object, ok := value.(map[string]any); ok {
		if (tool == "list_directory" || tool == "search_files") && len(object) == 2 {
			paths, pathsOK := object["paths"].([]any)
			truncated, truncOK := object["truncated"].(bool)
			if pathsOK && truncOK {
				title := "DIRECTORY LISTING"
				if tool == "search_files" {
					title = "SEARCH RESULTS"
				}
				lines := []string{title}
				for _, path := range paths {
					if _, ok := path.(string); !ok {
						return structuredValue(value, 0)
					}
					lines = append(lines, "  • "+path.(string))
				}
				state := "Complete"
				if truncated {
					state = "Truncated"
				}
				return strings.Join(append(lines, fmt.Sprintf("%d entries · %s", len(paths), state)), "\n")
			}
		}
		if tool == "file_info" && len(object) == 4 && object["name"] != nil && object["type"] != nil && object["size"] != nil && object["modified"] != nil {
			return "FILE INFORMATION\n" + structuredValue(object, 0)
		}
	}
	return structuredValue(value, 0)
}

// Preserve the porcelain status codes and paths, including rename entries.
func formatGitStatus(raw string) string {
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "## ") && (len(line) < 3 || line[2] != ' ') {
			return raw
		}
	}
	result := []string{"GIT STATUS"}
	var changes, untracked []string
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			result = append(result, "Branch  "+line[3:])
		} else if strings.HasPrefix(line, "?? ") {
			untracked = append(untracked, "  ??  "+line[3:])
		} else {
			changes = append(changes, "  "+line[:2]+"  "+line[3:])
		}
	}
	if len(changes) > 0 {
		result = append(result, "Changes")
		result = append(result, changes...)
	}
	if len(untracked) > 0 {
		result = append(result, "Untracked")
		result = append(result, untracked...)
	}
	result = append(result, fmt.Sprintf("%d changes", len(changes)+len(untracked)))
	return strings.Join(result, "\n")
}

func structuredValue(value any, depth int) string {
	// Bound recursion for hostile tool output. Original results remain in history.
	if depth >= 12 {
		encoded, _ := json.MarshalIndent(value, "", "  ")
		return string(encoded)
	}
	indent := strings.Repeat("  ", depth)
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			return "{}"
		}
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		var lines []string
		for _, key := range keys {
			lines = append(lines, indent+key+": "+strings.TrimPrefix(structuredValue(v[key], depth+1), indent+"  "))
		}
		return strings.Join(lines, "\n")
	case []any:
		if len(v) == 0 {
			return "[]"
		}
		var lines []string
		for _, item := range v {
			lines = append(lines, indent+"• "+strings.TrimPrefix(structuredValue(item, depth+1), indent+"  "))
		}
		return strings.Join(lines, "\n")
	case string:
		return strings.ReplaceAll(v, "\n", "\n"+indent+"  ")
	default:
		encoded, _ := json.Marshal(v)
		return string(encoded)
	}
}
