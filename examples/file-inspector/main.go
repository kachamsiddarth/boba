package main

import (
	"context"
	"log"
	"os"

	"github.com/boba-ai/boba/toolsdk"
	"github.com/boba-ai/file-inspector/inspector"
)

func main() {
	s := toolsdk.NewServer("file-inspector")
	for _, entry := range []struct {
		name, description string
		handler           func(context.Context, inspector.Input) (inspector.Report, error)
	}{
		{"inspect_repository", "Inspect a bounded sample of a repository", inspector.Repository},
		{"get_project_structure", "List source directories in a bounded scan", inspector.Structure},
		{"inspect_module", "Inspect a relative module directory within a workspace", inspector.Module},
		{"find_entry_points", "Find entry points in inspected source files", inspector.EntryPoints},
	} {
		if err := toolsdk.AddTool(s, entry.name, entry.description, entry.handler); err != nil {
			log.Print(err)
			os.Exit(1)
		}
	}
	if err := s.ServeUntilInterrupt(); err != nil {
		log.Print("server stopped")
		os.Exit(1)
	}
}
