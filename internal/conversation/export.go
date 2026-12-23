// Package conversation exports Boba's structured conversation history.
package conversation

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"boba/internal/llm"
)

var ErrEmpty = errors.New("no conversation or activity to export")

type Metadata struct {
	Workspace string
	Model     string
}

// Activity is an entry retained by the TUI, such as an interrupted prompt,
// a diagnostic, or a tool preview outside the completed transcript.
type Activity struct{ Label, Text string }

// Export writes a new transcript under the configured workspace. The caller
// supplies any known secret values for redaction and owns the history snapshot.
func Export(ctx context.Context, meta Metadata, history []llm.Message, secrets ...string) (string, error) {
	return ExportWithActivity(ctx, meta, history, nil, secrets...)
}

// ExportWithActivity saves completed history and supplemental activity using
// the same workspace boundary and credential redaction.
func ExportWithActivity(ctx context.Context, meta Metadata, history []llm.Message, activity []Activity, secrets ...string) (string, error) {
	if len(history) == 0 && len(activity) == 0 {
		return "", ErrEmpty
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(meta.Workspace) || filepath.Clean(meta.Workspace) == filepath.Dir(filepath.Clean(meta.Workspace)) {
		return "", errors.New("configure a valid workspace.root before exporting")
	}
	root, err := os.OpenRoot(meta.Workspace)
	if err != nil {
		return "", errors.New("cannot open the workspace for export")
	}
	defer root.Close()
	directory := filepath.Join(".boba", "exports")
	if err := root.MkdirAll(directory, 0700); err != nil {
		return "", errors.New("cannot create .boba/exports in the workspace")
	}

	now := time.Now()
	for range 8 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return "", errors.New("cannot generate a unique export name")
		}
		name := filepath.Join(directory, "boba-conversation-"+now.Format("2006-01-02-150405")+"-"+hex.EncodeToString(suffix[:])+".txt")
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", errors.New("cannot create the transcript in .boba/exports")
		}
		if err := writeExport(ctx, file, meta, now, history, activity, secrets); err != nil {
			if removeErr := root.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return "", errors.Join(err, errors.New("could not remove the incomplete export from .boba/exports"))
			}
			return "", err
		}
		return filepath.Join(meta.Workspace, name), nil
	}
	return "", errors.New("could not allocate a unique conversation export filename")
}

func writeExport(ctx context.Context, file io.WriteCloser, meta Metadata, now time.Time, history []llm.Message, activity []Activity, secrets []string) error {
	writer := bufio.NewWriter(file)
	err := format(ctx, writer, meta, now, history, activity, newRedactor(secrets))
	if err == nil {
		err = writer.Flush()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if err != nil {
		return errors.New("could not write the conversation export")
	}
	return nil
}
