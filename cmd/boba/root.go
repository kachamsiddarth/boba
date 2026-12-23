package main

import (
	"fmt"
	"io"

	"boba/internal/app"
	"boba/internal/config"

	"github.com/spf13/cobra"
)

func newRootCommand(out, errOut io.Writer, lookup func(string) (string, bool)) *cobra.Command {
	var configPath, logLevel string
	root := &cobra.Command{
		Use:               "boba",
		Version:           app.Version,
		Short:             "Your LLM. Your Tools. Your Runtime.",
		Long:              "Boba is a Go-powered AI agent runtime and developer-agent platform.\nOpen the interactive terminal with boba tui. Send one message with boba run.\nUse --config to select a YAML configuration file.",
		Args:              cobra.NoArgs,
		SilenceErrors:     true,
		SilenceUsage:      true,
		RunE:              func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	root.PersistentFlags().StringVar(&configPath, "config", "", "Read configuration from an explicit YAML file")
	root.PersistentFlags().StringVar(&logLevel, "log-level", "", "Log level: debug, info, warn, error (overrides BOBA_LOG_LEVEL)")
	root.AddCommand(newRunCommand(&configPath, &logLevel, lookup))
	root.AddCommand(newTUICommand(&configPath, &logLevel, lookup))
	root.AddCommand(newSessionsCommand(&configPath, &logLevel, lookup))
	root.AddCommand(newIntegrationsCommand(&configPath, &logLevel, lookup))
	root.AddCommand(newToolsCommand(&configPath, &logLevel, lookup))
	root.AddCommand(newSkillsCommand(&configPath))
	root.AddCommand(newMCPCommand(&configPath, lookup))
	root.AddCommand(newRadarEventCommand(&configPath))
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the Boba version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			getenv := func(name string) string {
				if lookup == nil {
					return ""
				}
				value, _ := lookup(name)
				return value
			}
			cfg, err := config.Load(configPath, getenv, logLevel)
			if err != nil {
				return err
			}
			application, err := app.New(cfg, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "boba", application.Version(cmd.Context()))
			return err
		},
	})
	return root
}
