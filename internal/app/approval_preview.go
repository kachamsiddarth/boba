package app

import (
	"encoding/json"
	"errors"
	"strings"

	"boba/internal/permissions"
	"boba/internal/tools"
)

var errPreview = errors.New("tool has no safe approval preview")

func (a *Application) previewForRegistry(registry *tools.Registry) permissions.Previewer {
	return func(name, snapshot string) (permissions.Preview, error) {
		tool, _ := registry.Get(name)
		if previewer, ok := tool.(interface {
			Preview(string) (permissions.Preview, error)
		}); ok {
			return previewer.Preview(snapshot)
		}
		return a.previewApproval(name, snapshot)
	}
}

func (a *Application) previewApproval(tool, snapshot string) (permissions.Preview, error) {
	var input map[string]json.RawMessage
	if err := json.Unmarshal([]byte(snapshot), &input); err != nil {
		return permissions.Preview{}, errPreview
	}
	var preview permissions.Preview
	field := func(label, name, fallback string) error {
		value := fallback
		if raw, ok := input[name]; ok {
			if err := json.Unmarshal(raw, &value); err != nil {
				return errPreview
			}
			delete(input, name)
		}
		preview.Details = append(preview.Details, permissions.Detail{Label: label, Value: value})
		return nil
	}
	if tool == "calculator" {
		preview.Operation = "Evaluate arithmetic"
		if err := field("Expression", "expression", ""); err != nil {
			return permissions.Preview{}, err
		}
		if strings.IndexFunc(preview.Details[0].Value, func(r rune) bool {
			return !strings.ContainsRune("0123456789.+-*/() \r\n\t", r)
		}) >= 0 {
			return permissions.Preview{}, errPreview
		}
	} else {
		if a.root == nil {
			return permissions.Preview{}, errPreview
		}
		preview.Details = append(preview.Details, permissions.Detail{Label: "Workspace", Value: a.root.Path()})
		switch tool {
		case "list_directory", "read_file", "search_files", "file_info":
			switch tool {
			case "list_directory":
				preview.Operation = "List a workspace directory"
			case "read_file":
				preview.Operation = "Read a workspace text file"
			case "search_files":
				preview.Operation = "Search workspace files"
			case "file_info":
				preview.Operation = "Read workspace path metadata"
			}
			if err := field("Path", "path", ""); err != nil {
				return permissions.Preview{}, err
			}
			if tool == "search_files" {
				if err := field("Filename pattern", "pattern", ""); err != nil {
					return permissions.Preview{}, err
				}
				if err := field("Literal content filter", "contains", ""); err != nil {
					return permissions.Preview{}, err
				}
			}
		case "git_status":
			preview.Operation = "Inspect Git status"
		case "git_branches":
			preview.Operation = "List local Git branches"
		case "git_diff":
			preview.Operation = "Inspect unstaged Git diff"
			if raw, ok := input["staged"]; ok {
				var staged bool
				if err := json.Unmarshal(raw, &staged); err != nil {
					return permissions.Preview{}, errPreview
				}
				if staged {
					preview.Operation = "Inspect staged Git diff"
				}
				delete(input, "staged")
			}
		case "git_log":
			preview.Operation = "Read recent Git commits"
			limit := "5"
			if raw, ok := input["limit"]; ok {
				var n int
				if err := json.Unmarshal(raw, &n); err != nil {
					return permissions.Preview{}, errPreview
				}
				limit = string(raw)
				delete(input, "limit")
			}
			preview.Details = append(preview.Details, permissions.Detail{Label: "Commit limit", Value: limit})
		default:
			return permissions.Preview{}, errPreview
		}
	}
	if len(input) != 0 {
		return permissions.Preview{}, errPreview
	}
	return preview, nil
}
