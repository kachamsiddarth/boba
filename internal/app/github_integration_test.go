package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/config"
	"boba/internal/credentials"
	"boba/internal/integrations/github"
	"boba/internal/llm"
	"boba/internal/permissions"
)

type fakeGitHubStore struct {
	read func(credentials.ProfileID) (credentials.Profile, error)
}

func (s fakeGitHubStore) Read(_ context.Context, id credentials.ProfileID) (credentials.Profile, error) {
	return s.read(id)
}
func (fakeGitHubStore) Delete(context.Context, credentials.ProfileID) error {
	panic("unexpected deletion")
}

type githubProfiles func(string) (github.TokenSource, error)

func (f githubProfiles) Source(profile string) (github.TokenSource, error) { return f(profile) }

type githubTransport func(*http.Request) (*http.Response, error)

func (f githubTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type githubApproval func(context.Context, permissions.ApprovalRequest) (permissions.Outcome, error)

func (f githubApproval) RequestApproval(ctx context.Context, request permissions.ApprovalRequest) (permissions.Outcome, error) {
	return f(ctx, request)
}

func TestGitHubRunAuthorizationSessionAndContext(t *testing.T) {
	const name = "github_list_issues"
	const allowedArgs = `{"repository":"Acme/Boba","state":"open","limit":1}`
	for _, test := range []struct {
		name       string
		policy     *permissions.Config
		args, want string
		calls      int32
	}{
		{"implicit compatibility denies", nil, allowedArgs, "current permission policy denies", 0},
		{"explicit deny", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Deny}}, allowedArgs, "current permission policy denies", 0},
		{"GitHub denies repository access", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, `{"repository":"acme/secret","state":"open"}`, "tool execution failed", 1},
		{"unauthorized", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, `{"repository":"acme/unauthorized","state":"open"}`, "tool execution failed", 1},
		{"forbidden", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, `{"repository":"acme/forbidden","state":"open"}`, "tool execution failed", 1},
		{"malformed repository", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, `{"repository":"acme/..","state":"open"}`, "tool execution failed", 0},
		{"schema", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, `{"repository":"acme/boba","state":"open","url":"https://example.invalid"}`, "invalid tool arguments", 0},
		{"allow", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.Allow}}, allowedArgs, "github.com/acme/boba/issues/42", 1},
		{"approval", &permissions.Config{Tools: map[string]permissions.Decision{name: permissions.RequireApproval}}, allowedArgs, "github.com/acme/boba/issues/42", 1},
		{"project default approval", nil, allowedArgs, "github.com/acme/boba/issues/42", 1},
		{"project default rejected", nil, allowedArgs, "tool approval was not granted", 0},
		{"project explicit empty policy", &permissions.Config{}, allowedArgs, "current permission policy denies", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			var requests, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				if req.URL.Query().Get("state") != "open" || req.Header.Get("Authorization") != "Bearer fake-token-marker" {
					t.Error("unexpected request to GitHub")
				}
				switch req.URL.Path {
				case "/repos/acme/boba/issues":
					fmt.Fprint(w, `[{"number":42,"title":"A bug","state":"open","body":"upstream-private-marker"}]`)
				case "/repos/acme/secret/issues":
					http.Error(w, "upstream-private-marker", http.StatusNotFound)
				case "/repos/acme/unauthorized/issues":
					http.Error(w, "upstream-private-marker", http.StatusUnauthorized)
				case "/repos/acme/forbidden/issues":
					http.Error(w, "upstream-private-marker", http.StatusForbidden)
				default:
					t.Errorf("unexpected GitHub endpoint: %s", req.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := githubTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" {
					t.Error("unexpected GitHub API origin")
					return nil, errors.New("unexpected GitHub API origin")
				}
				copy := req.Clone(req.Context())
				copy.URL.Scheme, copy.URL.Host = target.Scheme, target.Host
				return server.Client().Transport.RoundTrip(copy)
			})
			cfg := config.Default()
			cfg.Permissions = test.policy
			cfg.Context = &config.Context{TokenBudget: 4096, ResponseTokenReserve: 512}
			cfg.Storage.Path = filepath.Join(t.TempDir(), "session.db")
			if !strings.HasPrefix(test.name, "project ") {
				cfg.Integrations.GitHub = config.GitHub{Enabled: true, ClientID: "fixture-app"}
			}
			var log bytes.Buffer
			saved := credentials.Profile{AccountID: "1234", AccountLogin: "fixture-user", ConnectionID: authproto.Random(),
				AccessToken: "fake-token-marker", RefreshToken: "fake-refresh-marker",
				AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)}
			clientID := cfg.Integrations.GitHub.EffectiveClientID()
			local, err := github.NewLocalCredentials(clientID, fakeGitHubStore{read: func(id credentials.ProfileID) (credentials.Profile, error) {
				reads.Add(1)
				if id != (credentials.ProfileID{Service: "github", Registration: "github.com/" + clientID, Name: "default"}) {
					t.Fatal("unexpected credential profile")
				}
				return saved, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			a, err := New(cfg, &log, WithGitHubCredentials(local, transport))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Integrations.GitHub.UsesProjectApp() && cfg.Permissions == nil {
				for _, tool := range []string{"github_list_repositories", name, "github_list_pull_requests"} {
					decision, err := a.policy.Evaluate(ctx, permissions.Request{Tool: tool})
					if err != nil || decision != permissions.RequireApproval {
						t.Fatalf("stock policy for %s = %s, %v", tool, decision, err)
					}
				}
			}
			store, closeStore, err := OpenSessions(ctx, cfg, true)
			if err != nil {
				t.Fatal(err)
			}
			defer closeStore()
			session, err := store.Create(ctx, "github")
			if err != nil {
				t.Fatal(err)
			}
			old := strings.Repeat("history ", 1000)
			if err := store.Append(ctx, session, []llm.Message{
				{Role: llm.RoleUser, Content: old}, {Role: llm.RoleAssistant, Content: "saved"},
			}); err != nil {
				t.Fatal(err)
			}
			providerCalls, approvalCalls := 0, 0
			service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
				providerCalls++
				if req.Messages[0].Content != "list issues" {
					t.Fatal("context selector or integration registration did not apply")
				}
				wantTools := map[string]bool{}
				switch test.name {
				case "implicit compatibility denies":
					wantTools["calculator"] = false
				case "project default approval", "project default rejected":
					wantTools = map[string]bool{"calculator": false, "github_list_repositories": false, name: false, "github_list_pull_requests": false}
				case "GitHub denies repository access", "unauthorized", "forbidden", "malformed repository", "schema", "allow", "approval":
					wantTools[name] = false
				}
				if len(req.Tools) != len(wantTools) {
					t.Fatalf("provider received %d definitions, want %d available tools: %+v", len(req.Tools), len(wantTools), req.Tools)
				}
				for _, def := range req.Tools {
					if got, ok := wantTools[def.Name]; !ok || got {
						t.Fatalf("unexpected tool definition: %s", def.Name)
					}
					wantTools[def.Name] = true
					if def.Name == name && !strings.Contains(string(def.InputSchema), "repository") {
						t.Fatal("GitHub tool definition is missing its schema")
					}
				}
				if providerCalls == 1 {
					return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
						{ID: "github-call", Name: name, Arguments: json.RawMessage(test.args)},
					}}}, nil
				}
				if providerCalls != 2 || len(req.Messages) != 3 {
					t.Fatal("expected exactly one provider call with a tool result")
				}
				result := req.Messages[2]
				if result.Role != llm.RoleTool || result.ToolCallID != "github-call" || result.ToolName != name || !strings.Contains(result.Content, test.want) {
					t.Fatalf("unexpected tool result: %+v", result)
				}
				if strings.Contains(result.Content, "upstream-private-marker") {
					t.Fatal("provider saw excluded upstream content")
				}
				return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
			}), "fake", githubApproval(func(_ context.Context, request permissions.ApprovalRequest) (permissions.Outcome, error) {
				approvalCalls++
				if request.Tool != name || request.Preview.Operation == "" || requests.Load() != 0 || reads.Load() != 1 {
					t.Fatal("approval did not precede credential lookup and the request")
				}
				for _, detail := range request.Preview.Details {
					if detail.Label == "Repository" && detail.Value == "acme/boba" {
						if test.name == "project default rejected" {
							return permissions.Rejected, nil
						}
						return permissions.Approved, nil
					}
				}
				t.Fatal("preview did not identify the normalized target")
				return permissions.Rejected, nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			if requests.Load() != 0 || reads.Load() != 1 {
				t.Fatal("initialization should only validate the local profile")
			}
			response, err := service.RunSession(ctx, store, "github", "list issues")
			if err != nil || response.Message.Content != "done" || providerCalls != 2 ||
				requests.Load() != test.calls || reads.Load() != 1+test.calls {
				t.Fatalf("response=%+v error=%v provider calls=%d GitHub calls=%d profile reads=%d", response, err, providerCalls, requests.Load(), reads.Load())
			}
			if (approvalCalls == 1) != (test.name == "approval" || test.name == "project default approval" || test.name == "project default rejected") {
				t.Fatalf("approval calls=%d", approvalCalls)
			}
			_, history, err := store.Load(ctx, "github")
			if err != nil || len(history) != 6 || history[0].Content != old || history[4].ToolCallID != "github-call" {
				t.Fatalf("incorrect persisted history: len=%d, err=%v", len(history), err)
			}
			serialized, err := json.Marshal(history)
			if err != nil {
				t.Fatal(err)
			}
			for _, marker := range []string{"fake-token-marker", "fake-refresh-marker", "upstream-private-marker"} {
				if bytes.Contains(serialized, []byte(marker)) || strings.Contains(log.String(), marker) {
					t.Fatal("credential or excluded upstream content was exposed")
				}
			}
			if test.name == "unauthorized" && !strings.Contains(log.String(), "github connect") ||
				test.name == "forbidden" && !strings.Contains(log.String(), "check GitHub App installation") {
				t.Fatal("GitHub failure diagnostic missing")
			}
		})
	}
}

func TestGitHubUnavailableOrDisabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := config.Default()
		cfg.Integrations.GitHub = config.GitHub{Enabled: enabled, CredentialProfile: "missing-work"}
		var log bytes.Buffer
		profileLookups := 0
		a, err := New(cfg, &log, WithGitHubCredentials(githubProfiles(func(profile string) (github.TokenSource, error) {
			profileLookups++
			if profile != "missing-work" {
				t.Fatalf("unexpected profile lookup %q, want only the configured profile", profile)
			}
			return nil, fmt.Errorf("secret-marker: %w", credentials.ErrNotFound)
		}), nil))
		if err != nil {
			t.Fatal(err)
		}
		providerCalls := 0
		service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
			providerCalls++
			if len(req.Tools) != 1 || req.Tools[0].Name != "calculator" {
				t.Fatal("unavailable GitHub tools were advertised")
			}
			if providerCalls == 1 {
				return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "calculator-call", Name: "calculator", Arguments: json.RawMessage(`{"expression":"25 + 75"}`)},
				}}}, nil
			}
			if providerCalls != 2 || len(req.Messages) != 3 || req.Messages[2].Content != "100" {
				t.Fatal("calculator did not complete with GitHub unavailable")
			}
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
		}), "fake", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		if _, err := service.Run(context.Background(), "hello"); err != nil {
			t.Fatal(err)
		}
		if (profileLookups == 1) != enabled || strings.Contains(log.String(), "secret-marker") ||
			strings.Contains(log.String(), "credential profile is missing") != enabled {
			t.Fatalf("lookups=%d, diagnostic=%s", profileLookups, log.String())
		}
	}
}

func TestDefaultGitHubProviderLoadsWindowsProfile(t *testing.T) {
	if runtime.GOOS != "windows" || os.Getenv("BOBA_TEST_WINDOWS_CREDENTIALS") != "1" {
		t.Skip("requires opt-in disposable Windows credentials")
	}
	ctx := context.Background()
	store, err := credentials.OpenLocal()
	if err != nil {
		t.Fatal(err)
	}
	appID, name := "fixture-"+authproto.Random(), authproto.Random()
	if config.Default().Integrations.GitHub.EffectiveClientID() == "fixture-release-app" {
		appID = "fixture-release-app"
	}
	id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(appID), Name: name}
	err = store.WithTemporarySigningKey(ctx, func(key credentials.SigningKey) (err error) {
		defer func() { err = errors.Join(err, store.Delete(ctx, id)) }()
		if err := store.WithProfile(ctx, id, func(edit *credentials.Edit) error {
			edit.Replace(credentials.Profile{AccountID: "42", AccountLogin: "fixture-account", ConnectionID: authproto.Random(),
				SigningKey: key.Reference(), AccessToken: "test-vault-access", RefreshToken: "test-vault-refresh",
				AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)})
			return nil
		}); err != nil {
			return err
		}
		return runWithWindowsProfile(ctx, appID, name)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func runWithWindowsProfile(ctx context.Context, appID, name string) error {
	const tool = "github_list_repositories"
	var requests, providerCalls int
	transport := githubTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "api.github.com" || req.URL.Path != "/user/installations" || req.Header.Get("Authorization") != "Bearer test-vault-access" {
			return nil, errors.New("unexpected GitHub request")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"installations":[]}`))}, nil
	})
	cfg := config.Default()
	cfg.Integrations.GitHub.CredentialProfile = name
	if cfg.Integrations.GitHub.EffectiveClientID() != appID {
		cfg.Integrations.GitHub.Enabled = true
		cfg.Integrations.GitHub.ClientID = appID
	}
	cfg.Permissions = &permissions.Config{Tools: map[string]permissions.Decision{tool: permissions.Allow}}
	a, err := New(cfg, io.Discard, WithGitHubCredentials(nil, transport))
	if err != nil {
		return err
	}
	service, err := a.newWorkspaceRunService(fakeProvider(func(_ context.Context, req llm.Request) (llm.Response, error) {
		providerCalls++
		if len(req.Tools) != 4 {
			return llm.Response{}, errors.New("saved Windows profile did not enable GitHub tools")
		}
		if providerCalls == 1 {
			return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "repos", Name: tool, Arguments: json.RawMessage(`{}`)},
			}}}, nil
		}
		if len(req.Messages) != 3 || !strings.Contains(req.Messages[2].Content, `"items":[]`) {
			return llm.Response{}, errors.New("mocked GitHub result did not reach the agent")
		}
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
	}), "fake", nil)
	if err != nil {
		return err
	}
	defer service.Close()
	if requests != 0 {
		return errors.New("registration made a GitHub request")
	}
	result, err := service.Run(ctx, "List accessible repositories")
	if err != nil || result.Message.Content != "done" || requests != 1 || providerCalls != 2 {
		return fmt.Errorf("invalid GitHub run, REST requests=%d, provider calls=%d: %v", requests, providerCalls, err)
	}
	return nil
}
