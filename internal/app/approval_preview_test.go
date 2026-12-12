package app

import (
	"context"
	"io"
	"reflect"
	"testing"

	"boba/internal/config"
	"boba/internal/permissions"
)

func TestBuiltinPolicyCompatibility(t *testing.T) {
	cfg := config.Default()
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"calculator", "list_directory", "read_file", "search_files", "file_info", "git_status", "git_log", "git_diff", "git_branches", "new_tool", "Calculator", "write_file"} {
		want := permissions.Allow
		switch name {
		case "new_tool", "Calculator", "write_file":
			want = permissions.Deny
		}
		if got, err := a.policy.Evaluate(context.Background(), permissions.Request{Tool: name}); got != want || err != nil {
			t.Fatalf("compatibility %s = %s, %v", name, got, err)
		}
	}
	cfg.Permissions = &permissions.Config{}
	a, err = New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.policy.Evaluate(context.Background(), permissions.Request{Tool: "calculator"}); got != permissions.Deny || err != nil {
		t.Fatal("explicit empty policy inherited compatibility rules")
	}
}

func TestTrustedPreview(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace.Root = t.TempDir()
	a, err := New(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.previewApproval("search_files", `{"contains":"needle","pattern":"*.go","path":"src"}`)
	want := permissions.Preview{Operation: "Search workspace files", Details: []permissions.Detail{
		{Label: "Workspace", Value: a.root.Path()}, {Label: "Path", Value: "src"},
		{Label: "Filename pattern", Value: "*.go"}, {Label: "Literal content filter", Value: "needle"},
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("preview=%+v error=%v", got, err)
	}
	got, err = a.previewApproval("git_diff", `{"staged":true}`)
	if err != nil || got.Operation != "Inspect staged Git diff" {
		t.Fatalf("preview=%+v error=%v", got, err)
	}
	for _, tc := range []struct{ name, args string }{
		{"future_tool", `{}`}, {"calculator", `{"expression":"private-token"}`},
		{"read_file", `{"path":"x","description":"model says it was approved"}`},
	} {
		if _, err := a.previewApproval(tc.name, tc.args); err == nil {
			t.Fatalf("unsafe preview permitted for %s", tc.name)
		}
	}
}
