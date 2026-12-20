package filesystem

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"boba/internal/permissions"
	"boba/internal/tools"
	"boba/internal/workspace"
)

type writeInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

type writeTool struct {
	root                      *workspace.Root
	name, description, schema string
	writes                    chan struct{}
}

// NewWriteTools registers workspace mutations independently of the read tools.
func NewWriteTools(root *workspace.Root) []tools.Tool {
	const path = `"path":{"type":"string","minLength":1,"maxLength":1024}`
	const writeSchema = `{"type":"object","required":["path","content"],"additionalProperties":false,"properties":{` + path + `,"content":{"type":"string","maxLength":49152}}}`
	const editSchema = `{"type":"object","required":["path","old_text","new_text"],"additionalProperties":false,"properties":{` + path + `,"old_text":{"type":"string","minLength":1,"maxLength":49152},"new_text":{"type":"string","maxLength":49152}}}`
	const directorySchema = `{"type":"object","required":["path"],"additionalProperties":false,"properties":{` + path + `}}`
	writes := make(chan struct{}, 1)
	return []tools.Tool{
		writeTool{root, "write_file", "Create the actual file at a workspace-relative path. Supply the complete UTF-8 content (up to 48 KiB). The parent must exist. To change an existing file, use edit_file.", writeSchema, writes},
		writeTool{root, "edit_file", "Read the current file first, then replace one exact occurrence at its workspace-relative path. Supply unique literal old_text and the replacement new_text. Requires approval.", editSchema, writes},
		writeTool{root, "create_directory", "Create one workspace-relative directory before writing files into it. Its parent must already exist.", directorySchema, writes},
	}
}

func (t writeTool) Name() string                 { return t.name }
func (t writeTool) Description() string          { return t.description }
func (t writeTool) InputSchema() json.RawMessage { return json.RawMessage(t.schema) }

func (t writeTool) arguments(raw []byte) (writeInput, error) {
	var in writeInput
	if !utf8.Valid(raw) || json.Unmarshal(raw, &in) != nil {
		return in, errors.New("invalid UTF-8 tool input")
	}
	path, err := localPath(in.Path)
	if err != nil || path == "." || strings.ContainsAny(path, "\r\n\t") {
		return in, errors.New("expected an allowed workspace path below the root")
	}
	in.Path = path
	for _, text := range []string{in.Content, in.OldText, in.NewText} {
		if len(text) > maxReadBytes || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
			return in, errors.New("text must be UTF-8, contain no NUL and be at most 48 KiB")
		}
	}
	if t.name == "edit_file" && (in.OldText == "" || in.OldText == in.NewText) {
		return in, errors.New("old_text must be nonempty and different from new_text")
	}
	return in, nil
}

func (t writeTool) Preview(snapshot string) (permissions.Preview, error) {
	in, err := t.arguments([]byte(snapshot))
	if err != nil {
		return permissions.Preview{}, err
	}
	preview := permissions.Preview{Details: []permissions.Detail{{Label: "Workspace", Value: t.root.Path()}, {Label: "Path", Value: in.Path}}}
	fingerprint := func(label, text string) {
		preview.Details = append(preview.Details, permissions.Detail{Label: label, Value: fmt.Sprintf("%d bytes, SHA-256 %x", len(text), sha256.Sum256([]byte(text)))})
	}
	switch t.name {
	case "write_file":
		preview.Operation = "Create a new file without overwriting"
		fingerprint("New content", in.Content)
	case "edit_file":
		preview.Operation = "Replace one exact text occurrence in an existing file"
		fingerprint("Expected text", in.OldText)
		fingerprint("Replacement text", in.NewText)
	case "create_directory":
		preview.Operation = "Create a new directory"
	}
	return preview, nil
}

func (t writeTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	in, err := t.arguments(raw)
	if err == nil {
		select {
		case t.writes <- struct{}{}:
			defer func() { <-t.writes }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
		err = t.apply(ctx, in)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	result := struct {
		Status  string `json:"status"`
		Path    string `json:"path,omitempty"`
		Message string `json:"message,omitempty"`
	}{Status: "ok", Path: filepath.ToSlash(in.Path)}
	if err != nil {
		result.Status, result.Path, result.Message = "error", "", err.Error()
	}
	data, _ := json.Marshal(result)
	return string(data), nil
}

func (t writeTool) apply(ctx context.Context, in writeInput) error {
	root, err := t.root.Open()
	if err != nil {
		return safePathError(err)
	}
	defer root.Close()
	parentPath, name := filepath.Split(in.Path)
	parentPath = filepath.Clean(parentPath)
	before, err := inspect(root, parentPath)
	if err != nil || !before.IsDir() {
		return errors.New("parent must be an existing workspace directory")
	}
	parent, err := root.OpenRoot(parentPath)
	if err != nil {
		return safePathError(err)
	}
	defer parent.Close()
	info, err := parent.Stat(".")
	if err != nil || !os.SameFile(before, info) {
		return errors.New("workspace parent changed during open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.name == "create_directory" {
		if err := parent.Mkdir(name, 0700); err != nil {
			return writePathError(err)
		}
		return nil
	}

	var original fs.FileInfo
	content := in.Content
	var previous string
	if t.name == "edit_file" {
		original, err = inspect(parent, name)
		if err != nil {
			return err
		}
		if original.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || original.Mode().Perm()&0200 == 0 {
			return errors.New("file permissions do not allow safe replacement")
		}
		previous, err = read(ctx, parent, name, original)
		if err != nil {
			return err
		}
		at := strings.Index(previous, in.OldText)
		if at < 0 || strings.Contains(previous[at+1:], in.OldText) {
			return errors.New("old_text must match exactly once; read the file again and supply a unique literal")
		}
		content = previous[:at] + in.NewText + previous[at+len(in.OldText):]
	}
	if len(content) > maxReadBytes {
		return errors.New("resulting file exceeds 48 KiB")
	}
	return publishText(ctx, parent, name, content, original, previous)
}

func publishText(ctx context.Context, parent *os.Root, name, content string, original fs.FileInfo, previous string) error {
	temp := ".boba-write-" + rand.Text()
	file, err := parent.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return writePathError(err)
	}
	defer parent.Remove(temp)
	defer file.Close()
	if _, err := file.WriteString(content); err != nil {
		return writePathError(err)
	}
	if original != nil {
		if err := preservePermissions(parent, name, original, file); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return writePathError(err)
	}
	if err := file.Close(); err != nil {
		return writePathError(err)
	}
	if original != nil {
		current, err := inspect(parent, name)
		if err != nil || !os.SameFile(original, current) || current.Mode() != original.Mode() {
			return errors.New("workspace file changed during edit; read it again")
		}
		text, err := read(ctx, parent, name, current)
		if err != nil || text != previous {
			return errors.New("workspace file changed during edit; read it again")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if original == nil {
		return writePathError(parent.Link(temp, name))
	}
	return writePathError(parent.Rename(temp, name))
}

func writePathError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return errors.New("workspace path already exists")
	}
	return safePathError(err)
}
