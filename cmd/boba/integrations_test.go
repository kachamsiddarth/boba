package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"boba/internal/authproto"
	"boba/internal/config"
	"boba/internal/credentials"
	"boba/internal/integrations/github"
	"github.com/spf13/cobra"
)

func TestBrowserConnectRejectsRedirectedConsent(t *testing.T) {
	var out bytes.Buffer
	command := newRootCommand(&out, &out, nil)
	command.SetIn(strings.NewReader("yes\n"))
	command.SetArgs([]string{"integrations", "github", "connect", "--broker", "https://broker.example"})
	err := command.Execute()
	if err == nil || !strings.Contains(err.Error(), "interactive consent") || out.Len() != 0 {
		t.Fatalf("redirected consent was not rejected before opening the browser: %v, %s", err, &out)
	}
}

func TestLinkedGitHubDefaultsWithoutYAML(t *testing.T) {
	const fixtureApp = "fixture-release-app"
	if config.Default().Integrations.GitHub.EffectiveClientID() != fixtureApp {
		t.Skip("run with the fixture project App and broker linked into the test binary")
	}
	lookup := func(name string) (string, bool) {
		if strings.Contains(name, "GITHUB") {
			t.Fatal("GitHub management looked up an OAuth credential in the environment")
		}
		return "", false
	}
	var out bytes.Buffer
	command := newRootCommand(&out, &out, lookup)
	command.SetIn(strings.NewReader("yes\n"))
	command.SetArgs([]string{"integrations", "github", "connect"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "interactive consent") {
		t.Fatalf("default connect did not reach the existing consent check: %v", err)
	}
	// The original connect path persisted the broker-granted namespace and
	// normalized an empty profile name to default. Seed that exact namespace.
	savedID := credentials.ProfileID{Service: "github", Registration: "github.com/fixture-release-app", Name: "default"}
	vault := commandVault{savedID: {AccountID: "42", AccountLogin: "fixture-user", ConnectionID: authproto.Random(),
		AccessToken: "fixture-access", RefreshToken: "fixture-refresh",
		AccessExpires: time.Now().Add(time.Hour), RefreshExpires: time.Now().Add(24 * time.Hour)}}
	parent := &cobra.Command{Use: "github"}
	parent.AddCommand(githubProfileCommands(func() (config.GitHub, error) {
		cfg, err := config.Load("", nil, "")
		return cfg.Integrations.GitHub, err
	}, func(id string) (*github.LocalCredentials, error) {
		return github.NewLocalCredentials(id, vault)
	})...)
	parent.SetOut(&out)
	parent.SetArgs([]string{"status"})
	if err := parent.Execute(); err != nil || !strings.Contains(out.String(), "fixture-user (ID 42)") {
		t.Fatalf("status did not recognize the existing default profile: %v", err)
	}
}

type commandVault map[credentials.ProfileID]credentials.Profile

func (v commandVault) Read(_ context.Context, id credentials.ProfileID) (credentials.Profile, error) {
	if profile, ok := v[id]; ok {
		return profile, nil
	}
	return credentials.Profile{}, credentials.ErrNotFound
}

func (v commandVault) Delete(_ context.Context, id credentials.ProfileID) error {
	delete(v, id)
	return nil
}

func TestGitHubProfileCommands(t *testing.T) {
	selected := credentials.ProfileID{Service: "github", Registration: "github.com/fixture-app", Name: "work"}
	other := credentials.ProfileID{Service: "github", Registration: selected.Registration, Name: "default"}
	expires := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	profile := credentials.Profile{AccountID: "1234", AccountLogin: "fixture-user", ConnectionID: authproto.Random(),
		SigningKey: "private-key-reference", AccessToken: "private-access-marker", RefreshToken: "private-refresh-marker",
		AccessExpires: expires, RefreshExpires: expires.Add(time.Hour)}
	vault := commandVault{selected: profile, other: profile}
	execute := func(args ...string) (string, error) {
		var out bytes.Buffer
		parent := &cobra.Command{Use: "github", SilenceErrors: true, SilenceUsage: true}
		parent.AddCommand(githubProfileCommands(func() (config.GitHub, error) {
			return config.GitHub{ClientID: "fixture-app", CredentialProfile: "work"}, nil
		}, func(id string) (*github.LocalCredentials, error) {
			return github.NewLocalCredentials(id, vault)
		})...)
		parent.SetOut(&out)
		parent.SetErr(&out)
		parent.SetIn(strings.NewReader("yes\n"))
		parent.SetArgs(args)
		err := parent.Execute()
		for _, secret := range []string{profile.AccessToken, profile.RefreshToken, profile.ConnectionID, string(profile.SigningKey)} {
			if strings.Contains(out.String(), secret) || (err != nil && strings.Contains(err.Error(), secret)) {
				t.Fatal("credential metadata or secret was exposed")
			}
		}
		return out.String(), err
	}
	out, err := execute("status")
	for _, part := range []string{"status: connected", "profile: work", "fixture-user (ID 1234)", expires.Format(time.RFC3339),
		profile.RefreshExpires.Format(time.RFC3339), "Reconnect needed: no"} {
		if err != nil || !strings.Contains(out, part) {
			t.Fatalf("missing status field %q, error=%v", part, err)
		}
	}
	if out, err := execute("status", "--profile", "default"); err != nil || !strings.Contains(out, "Credential profile: default") {
		t.Fatal("--profile did not override the configured profile")
	}
	expired := profile
	expired.AccessExpires = expires.Add(-2 * time.Hour)
	vault[selected] = expired
	if out, err := execute("status"); err != nil || !strings.Contains(out, "access token expired") || !strings.Contains(out, "Reconnect needed: yes") {
		t.Fatal("status did not report an expired credential")
	}
	if _, err := execute("disconnect"); err == nil || len(vault) != 2 {
		t.Fatal("redirected confirmation allowed a disconnect")
	}
	if _, err := execute("disconnect", "--yes"); err != nil || len(vault) != 1 || vault[other] != profile {
		t.Fatal("disconnect did not remove just the selected profile")
	}
	if out, err := execute("status"); err != nil || !strings.Contains(out, "status: disconnected") || strings.Contains(out, "fixture-user") {
		t.Fatal("status did not report the missing profile")
	}
}

func TestGitHubNamedProfileLifecycle(t *testing.T) {
	vault := make(commandVault)
	const appID = "fixture-app"
	const registration = "github.com/" + appID
	defaultID := credentials.ProfileID{Service: "github", Registration: registration, Name: "default"}
	workID := credentials.ProfileID{Service: "github", Registration: registration, Name: "work"}
	expires := time.Now().UTC().Add(time.Hour)
	accounts := []credentials.Profile{
		{AccountID: "42", AccountLogin: "first-account", AccessToken: "first-access-marker", RefreshToken: "first-refresh-marker"},
		{AccountID: "79", AccountLogin: "second-account", AccessToken: "second-access-marker", RefreshToken: "second-refresh-marker"},
	}
	connects := 0
	execute := func(args ...string) (string, error) {
		var out bytes.Buffer
		parent := &cobra.Command{Use: "github", SilenceErrors: true, SilenceUsage: true}
		load := func() (config.GitHub, error) { return config.GitHub{ClientID: appID}, nil }
		parent.AddCommand(githubConnectCommand(load, func(_ *cobra.Command, cfg config.GitHub, broker string, fake bool) error {
			if broker != "https://broker.example" || fake || connects >= len(accounts) {
				t.Fatal("unexpected connect invocation")
			}
			id := credentials.ProfileID{Service: "github", Registration: authproto.GitHubRegistration(cfg.EffectiveClientID()), Name: cfg.CredentialProfile}
			account := accounts[connects]
			connects++
			account.ConnectionID = authproto.Random()
			account.AccessExpires, account.RefreshExpires = expires, expires.Add(time.Hour)
			vault[id] = account
			return nil
		}))
		parent.AddCommand(githubProfileCommands(load, func(id string) (*github.LocalCredentials, error) {
			return github.NewLocalCredentials(id, vault)
		})...)
		parent.SetOut(&out)
		parent.SetArgs(args)
		err := parent.Execute()
		for _, profile := range accounts {
			if strings.Contains(out.String(), profile.AccessToken) || strings.Contains(out.String(), profile.RefreshToken) ||
				(err != nil && (strings.Contains(err.Error(), profile.AccessToken) || strings.Contains(err.Error(), profile.RefreshToken))) {
				t.Fatal("credential material was exposed")
			}
		}
		return out.String(), err
	}
	for _, command := range []string{"connect", "status", "disconnect"} {
		for _, name := range []string{"", "../bad-profile", "bad\x1b[31m", strings.Repeat("x", 65)} {
			if _, err := execute(command, "--profile="+name); err == nil || !strings.Contains(err.Error(), "1 to 64 ASCII") || strings.Contains(err.Error(), "\x1b") {
				t.Fatalf("%s did not safely reject an invalid profile", command)
			}
		}
	}
	if _, err := execute("connect", "--broker", "https://broker.example"); err != nil {
		t.Fatal(err)
	}
	first, ok := vault[defaultID]
	if !ok || first.AccountID != "42" {
		t.Fatal("connect without --profile did not select default")
	}
	if _, err := execute("connect", "--broker", "https://broker.example", "--profile", "work"); err != nil {
		t.Fatal(err)
	}
	if len(vault) != 2 || vault[defaultID] != first || vault[workID].AccountID != "79" {
		t.Fatal("connecting a second profile changed the default account")
	}
	if out, err := execute("status", "--profile", "work"); err != nil || !strings.Contains(out, "second-account (ID 79)") || strings.Contains(out, "first-account") {
		t.Fatal("status did not select the named account")
	}
	if _, err := execute("disconnect", "--profile", "missing", "--yes"); err != nil || len(vault) != 2 || vault[defaultID] != first {
		t.Fatal("disconnecting an absent profile changed the vault")
	}
	if _, err := execute("disconnect", "--profile", "work", "--yes"); err != nil || len(vault) != 1 || vault[defaultID] != first {
		t.Fatal("disconnect changed the default account or left the selected profile behind")
	}
	if out, err := execute("status", "--profile", "work"); err != nil || !strings.Contains(out, "status: disconnected") || strings.Contains(out, "first-account") {
		t.Fatal("status for a missing profile did not fail closed")
	}
	if out, err := execute("status"); err != nil || !strings.Contains(out, "first-account (ID 42)") {
		t.Fatal("status without --profile did not preserve the default account")
	}
}
