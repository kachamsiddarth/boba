package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"boba/internal/app"
	"boba/internal/config"
	"github.com/spf13/cobra"
)

func newToolsCommand(configPath, logLevel *string, lookup func(string) (string, bool)) *cobra.Command {
	parent := &cobra.Command{Use: "tools", Short: "Manage local custom tool servers", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("choose a tools subcommand; use boba tools --help")
		},
	}
	for _, action := range []string{"list", "create", "build", "add", "inspect", "test", "remove"} {
		parent.AddCommand(&cobra.Command{
			Use: action + map[string]string{
				"build": " <directory>", "add": " <name> --command <absolute-path> [--timeout 10s] [--env NAME=SOURCE] [--arg value]",
				"inspect": " <name>", "test": " <name>", "remove": " <name>",
			}[action],
			Short:              strings.Title(action) + " custom tool servers",
			DisableFlagParsing: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
					return cmd.Help()
				}
				getenv := func(name string) string {
					if lookup == nil {
						return ""
					}
					value, _ := lookup(name)
					return value
				}
				cfg, err := config.Load(*configPath, getenv, *logLevel)
				if err != nil {
					return err
				}
				application, err := app.New(cfg, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				reader := bufio.NewReader(cmd.InOrStdin())
				prompt := func(question string) (string, error) {
					if _, err := fmt.Fprint(cmd.OutOrStdout(), question, ": "); err != nil {
						return "", err
					}
					line, err := reader.ReadString('\n')
					if err != nil && err != io.EOF {
						return "", err
					}
					if err == io.EOF && line == "" {
						return "", io.EOF
					}
					return strings.TrimSpace(line), nil
				}
				return application.ManageTools(cmd.Context(), action, args, cmd.OutOrStdout(), prompt)
			},
		})
	}
	return parent
}
