package conversation

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"boba/internal/llm"
)

const divider = "============================================================\n"

func format(ctx context.Context, out io.Writer, meta Metadata, now time.Time, history []llm.Message, activity []Activity, redact redactor) error {
	text := func(value string) string { return printable(redact.text(value)) }
	line := func(value string) string { return strings.ReplaceAll(text(value), "\n", " ") }
	if _, err := fmt.Fprintf(out, "%sBOBA — CONVERSATION EXPORT\n%s\nExported At: %s\nModel: %s\nWorkspace: %s\nTotal Messages: %d\n\n%s",
		divider, divider, now.Format(time.RFC3339), line(meta.Model), line(meta.Workspace), len(history), divider); err != nil {
		return err
	}
	for _, message := range history {
		if err := ctx.Err(); err != nil {
			return err
		}
		if message.Role == llm.RoleTool {
			status := ""
			if strings.HasPrefix(message.Content, "Tool error: ") {
				status = "Status: error\n"
			}
			result, ok := redact.json([]byte(message.Content))
			if !ok {
				result = text(message.Content)
			}
			if _, err := fmt.Fprintf(out, "\n[TOOL RESULT]\nTool: %s\nCall ID: %s\n%sResult:\n%s\n", line(message.ToolName), line(message.ToolCallID), status, printable(result)); err != nil {
				return err
			}
		} else if message.Content != "" || len(message.ToolCalls) == 0 {
			role := "MESSAGE"
			switch message.Role {
			case llm.RoleUser:
				role = "USER"
			case llm.RoleAssistant:
				role = "ASSISTANT"
			case llm.RoleSystem:
				role = "SYSTEM"
			}
			if _, err := fmt.Fprintf(out, "\n[%s]\n%s\n", role, text(message.Content)); err != nil {
				return err
			}
		}
		for _, call := range message.ToolCalls {
			if err := ctx.Err(); err != nil {
				return err
			}
			args := "(unavailable)"
			if len(call.Arguments) > 0 {
				if safe, ok := redact.json(call.Arguments); ok {
					args = printable(safe)
				} else {
					args = "(malformed JSON omitted)"
				}
			}
			if _, err := fmt.Fprintf(out, "\n[ASSISTANT TOOL CALL]\nTool: %s\nCall ID: %s\nArguments:\n%s\n", line(call.Name), line(call.ID), args); err != nil {
				return err
			}
		}
	}
	if len(activity) != 0 {
		if _, err := io.WriteString(out, "\n"+divider+"ADDITIONAL TUI ACTIVITY (INCLUDING INCOMPLETE TURNS)\n"+divider); err != nil {
			return err
		}
		for _, entry := range activity {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(out, "\n[%s]\n%s\n", line(entry.Label), text(entry.Text)); err != nil {
				return err
			}
		}
	}
	_, err := io.WriteString(out, "\n"+divider+"END OF CONVERSATION\n"+divider)
	return err
}

func printable(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Bidi_Control, r) {
			return '�'
		}
		return r
	}, value)
}
