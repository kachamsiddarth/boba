package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"boba/internal/authflow"
	"boba/internal/config"
	"boba/internal/credentials"
	githubintegration "boba/internal/integrations/github"
	"boba/internal/permissions"
	"github.com/spf13/cobra"
)

func newIntegrationsCommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	parent := &cobra.Command{Use: "integrations", Short: "Manage external integrations"}
	github := &cobra.Command{Use: "github", Short: "GitHub integration"}
	load := func() (config.GitHub, error) {
		cfg, err := config.Load(*configPath, func(name string) string {
			if lookup == nil {
				return ""
			}
			value, _ := lookup(name)
			return value
		}, *logLevel)
		return cfg.Integrations.GitHub, err
	}
	github.AddCommand(githubConnectCommand(load, connectGitHub))
	github.AddCommand(githubProfileCommands(load, func(clientID string) (*githubintegration.LocalCredentials, error) {
		return githubintegration.NewLocalCredentials(clientID, nil)
	}, true)...)
	parent.AddCommand(github)
	return parent
}

// githubProfileFlag supplies an empty override only when the flag was omitted.
func githubProfileFlag(cmd *cobra.Command, run func(*cobra.Command, string) error) *cobra.Command {
	var profile string
	cmd.Flags().StringVar(&profile, "profile", "", "Credential profile (uses the configured profile or default when omitted)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if !cmd.Flags().Changed("profile") {
			return run(cmd, "")
		}
		if !credentials.ValidProfileName(profile) {
			return errors.New("--profile must contain 1 to 64 ASCII letters, digits, underscores, or hyphens")
		}
		return run(cmd, profile)
	}
	return cmd
}

func selectedGitHubProfile(cfg config.GitHub, override string) string {
	if override != "" {
		return override
	}
	return cfg.ProfileName()
}

func githubConnectCommand(load func() (config.GitHub, error), authorize func(*cobra.Command, config.GitHub, string, bool) error) *cobra.Command {
	var origin string
	var fake bool
	connect := githubProfileFlag(&cobra.Command{
		Use: "connect", Short: "Connect a GitHub account using Device Flow", Args: cobra.NoArgs,
	}, func(cmd *cobra.Command, profile string) error {
		var cfg config.GitHub
		broker := origin
		if fake {
			if broker == "" {
				return errors.New("the development fake issuer requires --broker")
			}
		} else {
			var err error
			cfg, err = load()
			if err != nil {
				return err
			}
			for _, flag := range []string{"dev-protocol-key", "dev-manifest-root", "dev-root-epoch", "dev-root-not-before", "replace"} {
				if broker == "" && cmd.Flags().Changed(flag) {
					return errors.New("legacy broker flags require --broker")
				}
			}
		}
		cfg.CredentialProfile = selectedGitHubProfile(cfg, profile)
		return authorize(cmd, cfg, broker, fake)
	})
	connect.Flags().StringVar(&origin, "broker", "", "Override the trusted HTTPS broker origin for development")
	connect.Flags().BoolVar(&fake, "dev-fake-issuer", false, "development only: test browser handoff without connecting GitHub")
	connect.Flags().Bool("replace", false, "Request replacement of the selected profile after confirmation")
	connect.Flags().String("dev-protocol-key", "", "Development only: out-of-band broker Ed25519 public key (base64url)")
	connect.Flags().String("dev-manifest-root", "", "Development only: out-of-band manifest Ed25519 root (base64url)")
	connect.Flags().String("dev-root-epoch", "", "Development only: manifest root epoch")
	connect.Flags().Int64("dev-root-not-before", 0, "Development only: root validity start in Unix seconds")
	return connect
}

func connectGitHub(cmd *cobra.Command, cfg config.GitHub, broker string, fake bool) error {
	if broker == "" {
		if !cfg.Enabled {
			return errors.New("GitHub integration is disabled in configuration")
		}
		consent := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
		defer consent.Close()
		outcome, err := consent.confirm(cmd.Context(), "Start GitHub authorization and open the browser? [y/N]: ")
		if err != nil {
			return err
		}
		if outcome != permissions.Approved {
			return errors.New("GitHub authorization requires explicit interactive consent")
		}
		profiles := githubintegration.NewDeviceProfiles(cfg.EffectiveClientID(), nil)
		login, err := profiles.Connect(cmd.Context(), cfg.ProfileName(), false, func(uri, code string) {
			fmt.Fprintf(cmd.OutOrStdout(), "Open %s and enter code %s. Press Ctrl+C to cancel.\n", uri, code)
			_ = openBrowser(cmd.Context(), uri)
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Connected as %s. Install the GitHub App on the repositories you want to access.\n", login)
		return err
	}
	client, err := authflow.NewClient(broker, nil)
	if err != nil {
		return err
	}
	consent := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
	defer consent.Close()
	action := "GitHub authorization"
	if fake {
		action = "a test-only GitHub handoff"
	}
	outcome, err := consent.confirm(cmd.Context(), fmt.Sprintf("Open the browser for %s via %s? [y/N]: ", action, broker))
	if err != nil {
		return err
	}
	if outcome != permissions.Approved {
		return errors.New("browser handoff requires explicit interactive consent")
	}
	if !fake {
		var trust authflow.ReleaseTrust
		flags := cmd.Flags()
		if flags.Changed("dev-protocol-key") || flags.Changed("dev-manifest-root") ||
			flags.Changed("dev-root-epoch") || flags.Changed("dev-root-not-before") {
			protocol, _ := flags.GetString("dev-protocol-key")
			root, _ := flags.GetString("dev-manifest-root")
			epoch, _ := flags.GetString("dev-root-epoch")
			notBefore, _ := flags.GetInt64("dev-root-not-before")
			trust, err = authflow.DevelopmentReleaseTrust(broker, cfg.EffectiveClientID(), protocol, root, epoch, notBefore)
		} else {
			trust, err = authflow.ProjectReleaseTrust(broker, cfg.EffectiveClientID())
		}
		if err != nil {
			return errors.New("no matching GitHub release trust is configured; development brokers require all four out-of-band public trust flags")
		}
		client, err = client.WithReleaseTrust(trust)
		if err != nil {
			return err
		}
	}
	replace := false
	if !fake {
		replace, _ = cmd.Flags().GetBool("replace")
		if replace {
			outcome, err := consent.confirm(cmd.Context(), fmt.Sprintf("Replace GitHub profile %q after verifying the same account? [y/N]: ", cfg.ProfileName()))
			if err != nil {
				return err
			}
			if outcome != permissions.Approved {
				return errors.New("profile replacement requires interactive confirmation")
			}
		}
	}
	store, err := credentials.OpenLocal()
	if err != nil {
		return err
	}
	launch := func(ctx context.Context, target string) error {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Opening browser for authorization…"); err != nil {
			return err
		}
		return openBrowser(ctx, target)
	}
	if fake {
		err = store.WithTemporarySigningKey(cmd.Context(), func(key credentials.SigningKey) error {
			return client.Connect(cmd.Context(), key, launch)
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Development handoff completed. No GitHub account was connected.")
		return err
	}
	login, err := client.ConnectGitHub(cmd.Context(), store, cfg.CredentialProfile, cfg.EffectiveClientID(), launch, replace)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Connected to GitHub as %s. Credentials saved securely.\n", login)
	return err
}

func githubProfileCommands(load func() (config.GitHub, error), open func(string) (*githubintegration.LocalCredentials, error), deviceDefault ...bool) []*cobra.Command {
	var legacyStatus, legacyDisconnect bool
	useDevice := len(deviceDefault) > 0 && deviceDefault[0]
	status := githubProfileFlag(&cobra.Command{
		Use: "status", Short: "Show the saved GitHub connection", Args: cobra.NoArgs,
	}, func(cmd *cobra.Command, profile string) error {
		cfg, err := load()
		if err != nil {
			return err
		}
		name := selectedGitHubProfile(cfg, profile)
		if useDevice && !legacyStatus {
			info, err := githubintegration.NewDeviceProfiles(cfg.EffectiveClientID(), nil).Status(cmd.Context(), name)
			if errors.Is(err, credentials.ErrNotFound) {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "GitHub status: disconnected\nCredential profile: %s\n", name)
				return err
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "GitHub status: connected\nCredential profile: %s\nAccount: %s (ID %s)\nAccess token expires: %s\nRefresh token expires: %s\nRefresh available: %t\n",
				name, info.Login, info.AccountID, info.AccessUntil.Format(time.RFC3339), info.RefreshUntil.Format(time.RFC3339), info.RefreshAvailable)
			return err
		}
		local, err := open(cfg.EffectiveClientID())
		var info githubintegration.ProfileStatus
		if err == nil {
			info, err = local.Status(cmd.Context(), name)
		}
		if cmd.Context().Err() != nil {
			return cmd.Context().Err()
		}
		var out strings.Builder
		state, reconnect := "connected", "no (local check only)"
		if err != nil {
			state, reconnect = "disconnected", "yes, or resolve the storage/configuration issue below"
		}
		fmt.Fprintf(&out, "GitHub status: %s\nCredential profile: %s\n", state, name)
		if info.Login != "" {
			fmt.Fprintf(&out, "Account: %s (ID %s)\nAccess token expires: %s\nRefresh token expires: %s\n",
				info.Login, info.AccountID, info.AccessExpires.UTC().Format(time.RFC3339), info.RefreshExpires.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(&out, "Reconnect needed: %s\n", reconnect)
		if err != nil {
			fmt.Fprintln(&out, githubintegration.CredentialDiagnostic(err))
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), out.String())
		return err
	})
	var yes bool
	disconnect := githubProfileFlag(&cobra.Command{
		Use: "disconnect", Short: "Remove the saved local GitHub connection", Args: cobra.NoArgs,
	}, func(cmd *cobra.Command, profile string) error {
		cfg, err := load()
		if err != nil {
			return err
		}
		name := selectedGitHubProfile(cfg, profile)
		if !yes {
			consent := approvalForTerminal(cmd.InOrStdin(), cmd.ErrOrStderr())
			defer consent.Close()
			outcome, err := consent.confirm(cmd.Context(), fmt.Sprintf("Remove local GitHub credential profile %q? [y/N]: ", name))
			if err != nil {
				return err
			}
			if outcome != permissions.Approved {
				return errors.New("disconnect requires interactive confirmation or --yes")
			}
		}
		if useDevice && !legacyDisconnect {
			if err := githubintegration.NewDeviceProfiles(cfg.EffectiveClientID(), nil).Disconnect(cmd.Context(), name); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "GitHub credential profile %q is disconnected locally. Revoke authorization or uninstall the app in GitHub settings if needed.\n", name)
			return err
		}
		local, err := open(cfg.EffectiveClientID())
		if err != nil {
			return errors.New(githubintegration.CredentialDiagnostic(err))
		}
		if err := local.Disconnect(cmd.Context(), name); err != nil {
			if cmd.Context().Err() != nil {
				return cmd.Context().Err()
			}
			return fmt.Errorf("could not remove local GitHub profile: %s", githubintegration.CredentialDiagnostic(err))
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "GitHub credential profile %q is disconnected locally.\n", name)
		return err
	})
	disconnect.Flags().BoolVar(&yes, "yes", false, "Confirm local credential removal without prompting")
	if useDevice {
		status.Flags().BoolVar(&legacyStatus, "legacy-broker", false, "Inspect credentials created using the legacy broker")
		disconnect.Flags().BoolVar(&legacyDisconnect, "legacy-broker", false, "Remove credentials created using the legacy broker")
	}
	return []*cobra.Command{status, disconnect}
}
