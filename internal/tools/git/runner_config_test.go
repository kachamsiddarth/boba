package git

import "testing"

func TestVSCodeBranchMetadataAllowlist(t *testing.T) {
	for _, tc := range []struct {
		key     string
		allowed bool
	}{
		{"branch.main.vscode-merge-base", true},
		{"branch.feature/topic.v2.vscode-merge-base", true},
		{"branch.修正.vscode-merge-base", true},
		{"branch.feature/topic.remote", true},
		{"branch.feature/topic.merge", true},
		{"branch.main.vscode-merge-base-extra", false},
		{"branch.main.rebase", false},
		{"branch..vscode-merge-base", false},
		{"branch.-main.vscode-merge-base", false},
		{"branch.HEAD.vscode-merge-base", false},
		{"branch.main..two.vscode-merge-base", false},
		{"branch.main/.hidden.vscode-merge-base", false},
		{"branch.main/team.lock.vscode-merge-base", false},
		{"branch.main//two.vscode-merge-base", false},
		{"branch.main/.vscode-merge-base", false},
		{"branch.main@{1}.vscode-merge-base", false},
		{"branch.main two.vscode-merge-base", false},
		{"branch.main\ttwo.vscode-merge-base", false},
		{"branch.main\\two.vscode-merge-base", false},
		{"core.fsmonitor", false},
		{"filter.example.process", false},
		{"include.path", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			// Match the output format of Git config --null --list.
			if got := supportedConfig(tc.key + "\norigin/main\x00"); got != tc.allowed {
				t.Fatalf("allowed = %t, want %t", got, tc.allowed)
			}
		})
	}
}
