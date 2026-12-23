package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"boba/internal/config"
	"boba/internal/mcpclient"
	"boba/internal/permissions"
	"boba/internal/tools"
	"github.com/spf13/cobra"
)

func newMCPCommand(configPath *string, lookup func(string) (string, bool)) *cobra.Command {
	group := &cobra.Command{Use: "mcp", Short: "Inspect configured MCP servers and capabilities"}
	for _, action := range []string{"list", "validate", "show", "test", "tools", "resources", "prompts"} {
		cmd := &cobra.Command{Use: action + " SERVER", Args: cobra.ExactArgs(1)}
		if action == "list" || action == "validate" {
			cmd.Use = action
			cmd.Args = cobra.NoArgs
		}
		cmd.RunE = func(c *cobra.Command, args []string) error {
			cfg, err := config.Load(*configPath, nil, "")
			if err != nil {
				return err
			}
			out := c.OutOrStdout()
			switch action {
			case "list":
				for _, name := range slices.Sorted(maps.Keys(cfg.MCP.Servers)) {
					server := cfg.MCP.Servers[name]
					if _, err := fmt.Fprintf(out, "%s\t%s\tenabled=%t\tnot probed\n", name, server.Transport, cfg.MCP.Enabled && server.IsEnabled()); err != nil {
						return err
					}
				}
				if len(cfg.MCP.Servers) == 0 {
					_, err = fmt.Fprintln(out, "No MCP servers configured.")
				}
				return err
			case "validate":
				_, err = fmt.Fprintln(out, "MCP configuration is valid. Servers were not contacted.")
				return err
			}
			name := args[0]
			server, ok := cfg.MCP.Servers[name]
			if !ok {
				return errors.New("MCP server is not configured")
			}
			cfg.MCP.Servers = map[string]config.MCPServer{name: server}
			get := func(key string) string {
				if lookup == nil {
					return ""
				}
				value, _ := lookup(key)
				return value
			}
			registry := tools.NewRegistry()
			manager := mcpclient.Open(c.Context(), cfg.MCP, get, registry, "")
			defer manager.Close()
			status := manager.Status()[0]
			if action == "show" || action == "test" {
				summary := struct {
					Name, Transport, Status, Protocol, Issue string
					Enabled, StderrReceived                  bool
					Tools, Resources, Prompts, RejectedTools int
				}{status.Name, status.Transport, status.State, status.Protocol, status.Issue, status.Enabled, status.StderrReceived,
					len(status.Tools), len(status.Resources), len(status.Prompts), status.RejectedTools}
				if err := json.NewEncoder(out).Encode(summary); err != nil {
					return err
				}
				if action == "test" && status.State != "connected" {
					return errors.New("MCP connection test failed")
				}
				return nil
			}
			if status.State != "connected" {
				return errors.New("MCP server unavailable; inspect its status with mcp show")
			}
			encoder := json.NewEncoder(out)
			switch action {
			case "resources":
				return encoder.Encode(status.Resources)
			case "prompts":
				return encoder.Encode(status.Prompts)
			case "tools":
				rules := permissions.Config{}
				if cfg.Permissions != nil {
					rules = *cfg.Permissions
				}
				policy, err := permissions.NewPolicy(rules)
				if err != nil {
					return err
				}
				return mcpToolList(c.Context(), encoder, registry, policy, status)
			}
			return nil
		}
		group.AddCommand(cmd)
	}
	return group
}

func mcpToolList(ctx context.Context, encoder *json.Encoder, registry *tools.Registry, policy permissions.PolicyEngine, server mcpclient.Status) error {
	statuses, err := registry.Availability(ctx, policy)
	if err != nil {
		return err
	}
	type row struct {
		Name, RemoteName, Server, Description string
		Permission                            permissions.Decision
		SchemaType                            string
		SchemaBytes                           int
	}
	rows := make([]row, 0, len(statuses))
	remoteNames := make(map[string]string, len(server.Tools))
	for _, info := range server.Tools {
		remoteNames[info.Name] = info.RemoteName
	}
	for _, status := range statuses {
		def := status.Definition
		if !strings.HasPrefix(def.Name, "mcp_"+server.Name+"_") && !strings.HasPrefix(def.Name, "mcp_encoded_"+server.Name+"__") {
			continue
		}
		rows = append(rows, row{def.Name, remoteNames[def.Name], server.Name, def.Description, status.Decision, "object", len(def.InputSchema)})
	}
	return encoder.Encode(rows)
}
