package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	_ "time/tzdata"

	"github.com/spf13/cobra"

	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/mcp"
	"github.com/Tonyogo/gt-hub/internal/version"
)

type globalFlags struct {
	context string
	server  string
	key     string
	jsonOut bool
	format  string
}

func currentEnvMap() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if idx := strings.IndexByte(entry, '='); idx > 0 {
			out[entry[:idx]] = entry[idx+1:]
		}
	}
	return out
}

func resolveEffective(g *globalFlags, localServer, localKey, localContext string) config.EffectiveConfig {
	srv := localServer
	if srv == "" {
		srv = g.server
	}
	key := localKey
	if key == "" {
		key = g.key
	}
	ctx := localContext
	if ctx == "" {
		ctx = g.context
	}
	eff, err := config.DefaultStore().GetEffectiveConfig(srv, key, ctx, currentEnvMap())
	if err != nil {
		if srv == "" {
			srv = config.DefaultServerURL
		}
		if ctx == "" {
			ctx = "default"
		}
		return config.EffectiveConfig{Server: srv, Key: key, Context: ctx}
	}
	return eff
}

func newRootCmd(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	gf := &globalFlags{}
	vInfo := version.Get()

	rootCmd := &cobra.Command{
		Use:     "gt [GLOBAL_OPTIONS] COMMAND [ARGS...]",
		Short:   "gt (Gemini Terminal) - Unified Docker-Style Terminal CLI",
		Long:    "gt (Gemini Terminal) - Unified Docker-Style Terminal CLI",
		Version: version.FormatShort(vInfo),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	rootCmd.SetIn(stdin)
	rootCmd.SetOut(stdout)
	rootCmd.SetErr(stderr)
	rootCmd.SetVersionTemplate("{{.Version}}\n")

	// Align -v/--version with existing TS CLI
	rootCmd.Flags().BoolP("version", "v", false, "Output the version number")
	rootCmd.PersistentFlags().StringVarP(&gf.context, "context", "c", "", "Target Hub context to use (overrides current-context)")
	rootCmd.PersistentFlags().StringVarP(&gf.server, "server", "s", "", "Hub server URL (Default: env GT_SERVER or http://localhost:8000)")
	rootCmd.PersistentFlags().StringVarP(&gf.key, "key", "k", "", "Admin secret key (Default: env GT_KEY)")
	rootCmd.PersistentFlags().BoolVar(&gf.jsonOut, "json", false, "Output in JSON format")
	rootCmd.PersistentFlags().StringVar(&gf.format, "format", "", "Format output using Go/Docker template (e.g. 'table {{.ID}}\\t{{.Name}}')")

	rootCmd.AddCommand(newVersionCmd(gf, stdout))
	rootCmd.AddCommand(newMcpCmd(gf, stdin, stdout))

	return rootCmd
}

func newVersionCmd(gf *globalFlags, stdout io.Writer) *cobra.Command {
	var clientOnly bool
	var jsonOut bool
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Show full gt version and environment information",
		RunE: func(cmd *cobra.Command, args []string) error {
			clientInfo := version.Get()
			useJSON := jsonOut || gf.jsonOut
			eff := resolveEffective(gf, srv, key, ctxName)

			if useJSON {
				out := map[string]any{"client": clientInfo}
				if !clientOnly {
					out["server"] = map[string]any{
						"url":   eff.Server,
						"error": "remote version lookup available in Stage 1",
					}
				}
				enc := json.NewEncoder(stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			fmt.Fprintln(stdout, "Client:")
			fmt.Fprintf(stdout, "  Version:    %s\n", clientInfo.Version)
			fmt.Fprintf(stdout, "  Git Commit: %s\n", clientInfo.GitCommit)
			fmt.Fprintf(stdout, "  Build Time: %s\n", clientInfo.BuildTime)
			fmt.Fprintf(stdout, "  OS/Arch:    %s\n", clientInfo.Platform)
			if !clientOnly {
				fmt.Fprintln(stdout, "")
				fmt.Fprintf(stdout, "Server (%s):\n", eff.Server)
				fmt.Fprintln(stdout, "  Error:      remote version lookup available in Stage 1")
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&clientOnly, "client", false, "Only print client version (offline mode)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output in JSON format")
	cmd.Flags().StringVarP(&srv, "server", "s", "", "Hub server URL")
	cmd.Flags().StringVarP(&key, "key", "k", "", "Admin secret key")
	cmd.Flags().StringVarP(&ctxName, "context", "c", "", "Target Hub context")
	return cmd
}

func newMcpCmd(gf *globalFlags, stdin io.Reader, stdout io.Writer) *cobra.Command {
	var readOnly bool
	var nodesCSV string
	var maxOutput int
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio",
		RunE: func(cmd *cobra.Command, args []string) error {
			eff := resolveEffective(gf, srv, key, ctxName)
			var allowedNodes []string
			if nodesCSV != "" {
				for _, part := range strings.Split(nodesCSV, ",") {
					if trimmed := strings.TrimSpace(part); trimmed != "" {
						allowedNodes = append(allowedNodes, trimmed)
					}
				}
			}

			policy := &mcp.SecurityPolicy{
				ReadOnly:       readOnly,
				AllowedNodes:   allowedNodes,
				MaxOutputChars: maxOutput,
			}
			adapter := mcp.NewRestAdapter(eff.Server, eff.Key, nil)
			engine := mcp.NewEngine(adapter, policy)

			scanner := bufio.NewScanner(stdin)
			const maxScannerCapacity = 10 * 1024 * 1024
			scanner.Buffer(make([]byte, 64*1024), maxScannerCapacity)

			for scanner.Scan() {
				line := scanner.Text()
				if resp, ok := engine.HandleRawLine(cmd.Context(), line); ok {
					fmt.Fprintln(stdout, resp)
				}
			}
			return scanner.Err()
		},
	}

	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Run in read-only mode (only exposes read tools)")
	cmd.Flags().StringVar(&nodesCSV, "nodes", "", "Comma-separated allowlist of permitted node IDs or names")
	cmd.Flags().IntVar(&maxOutput, "max-output", 0, "Maximum output characters before truncation (default: 32768)")
	cmd.Flags().StringVarP(&srv, "server", "s", "", "Hub server URL")
	cmd.Flags().StringVarP(&key, "key", "k", "", "Admin secret key")
	cmd.Flags().StringVarP(&ctxName, "context", "c", "", "Target Hub context")
	return cmd
}

func main() {
	root := newRootCmd(os.Stdin, os.Stdout, os.Stderr)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
