package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"boba/internal/app"
	"boba/internal/config"

	"github.com/spf13/cobra"
)

func newSkillsCommand(configPath *string) *cobra.Command {
	group := &cobra.Command{Use: "skills", Short: "Inspect local agent skills"}
	for _, action := range []string{"list", "show", "validate"} {
		command := &cobra.Command{Use: action, Args: cobra.NoArgs}
		switch action {
		case "list":
			command.Short = "List discovered skills and conflicts"
		case "show":
			command.Use, command.Short, command.Args = "show NAME", "Inspect a skill and its resources", cobra.ExactArgs(1)
		case "validate":
			command.Short = "Validate discovered skill packages"
		}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(*configPath, nil, "")
			if err != nil {
				return err
			}
			if !cfg.Skills.Enabled {
				if action == "show" {
					return errors.New("skills are disabled; enable skills.enabled in configuration")
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "Skills are disabled. Set skills.enabled in configuration.")
				return err
			}
			catalog, err := app.DiscoverSkills(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			for _, problem := range catalog.Diagnostics() {
				fmt.Fprintf(cmd.ErrOrStderr(), "Invalid skill or root %q: %s\n", problem.Location, problem.Problem)
			}
			if action == "validate" {
				problems := len(catalog.Diagnostics())
				valid := 0
				for _, skill := range catalog.Entries() {
					if _, err := catalog.Load(cmd.Context(), skill.Name); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "Invalid skill %q: %s\n", skill.Name, err)
						problems++
					} else {
						valid++
					}
				}
				if problems != 0 {
					return fmt.Errorf("skill validation found %d problem(s)", problems)
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%d valid skill package(s).\n", valid)
				return err
			}
			if action == "show" {
				for _, skill := range catalog.Entries() {
					if skill.Name != args[0] {
						continue
					}
					if _, err := catalog.Load(cmd.Context(), skill.Name); err != nil {
						return err
					}
					files, limited, err := skill.Resources()
					if err != nil {
						return err
					}
					return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
						Name, Description, Directory, Status, License, Compatibility string
						Metadata                                                     map[string]string
						Resources                                                    []string
						ResourceListLimited                                          bool
					}{skill.Name, skill.Description, skill.Directory, "valid", skill.License, skill.Compatibility, skill.Metadata.Metadata, files, limited})
				}
				return errors.New("skill unavailable; use boba skills list")
			}
			if len(catalog.Entries()) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No valid skill metadata found.")
				return err
			}
			for _, skill := range catalog.Entries() {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s [valid metadata] %q — %q\n", skill.Name, skill.Description, skill.Directory); err != nil {
					return err
				}
			}
			return nil
		}
		group.AddCommand(command)
	}
	return group
}
