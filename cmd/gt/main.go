package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Tonyogo/gt-hub/internal/agent"
	"github.com/Tonyogo/gt-hub/internal/client"
	"github.com/Tonyogo/gt-hub/internal/config"
	"github.com/Tonyogo/gt-hub/internal/mcp"
	"github.com/Tonyogo/gt-hub/internal/server"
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

func newClientEnv(g *globalFlags, localServer, localKey, localContext string, stdin io.Reader, stdout, stderr io.Writer) *client.ClientEnv {
	eff := resolveEffective(g, localServer, localKey, localContext)
	isTTY := false
	if f, ok := stdin.(*os.File); ok {
		isTTY = term.IsTerminal(int(f.Fd()))
	}
	return &client.ClientEnv{
		Server:  eff.Server,
		Key:     eff.Key,
		Context: eff.Context,
		Store:   config.DefaultStore(),
		Streams: client.IOStreams{
			In:    stdin,
			Out:   stdout,
			Err:   stderr,
			IsTTY: isTTY,
		},
	}
}

func signalContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func addConnectionFlags(cmd *cobra.Command, srv, key, ctxName *string) {
	cmd.Flags().StringVarP(srv, "server", "s", "", "Hub server URL")
	cmd.Flags().StringVarP(key, "key", "k", "", "Admin secret key")
	cmd.Flags().StringVarP(ctxName, "context", "c", "", "Target Hub context")
}

func newRootCmd(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	gf := &globalFlags{}
	vInfo := version.Get()

	rootCmd := &cobra.Command{
		Use:           "gt [GLOBAL_OPTIONS] COMMAND [ARGS...]",
		Short:         "gt (Gemini Terminal) - Unified Docker-Style Terminal CLI",
		Long:          "gt (Gemini Terminal) - Unified Docker-Style Terminal CLI",
		Version:       version.FormatShort(vInfo),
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

	rootCmd.Flags().BoolP("version", "v", false, "Output the version number")
	rootCmd.PersistentFlags().StringVarP(&gf.context, "context", "c", "", "Target Hub context to use (overrides current-context)")
	rootCmd.PersistentFlags().StringVarP(&gf.server, "server", "s", "", "Hub server URL (Default: env GT_SERVER or http://localhost:8000)")
	rootCmd.PersistentFlags().StringVarP(&gf.key, "key", "k", "", "Admin secret key (Default: env GT_KEY)")
	rootCmd.PersistentFlags().BoolVar(&gf.jsonOut, "json", false, "Output in JSON format")
	rootCmd.PersistentFlags().StringVar(&gf.format, "format", "", "Format output using Go/Docker template (e.g. 'table {{.ID}}\\t{{.Name}}')")

	rootCmd.AddCommand(newVersionCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newNodesCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newPsCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newExecCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newCpCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newForwardCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newProxyCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newSpeedtestCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newTaskCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newCronCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newAgentCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newAuthCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newLoginCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newLogoutCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newConfigCmd(gf, stdin, stdout, stderr))
	rootCmd.AddCommand(newMcpCmd(gf, stdin, stdout))
	rootCmd.AddCommand(newHubCmd())

	return rootCmd
}

func newVersionCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var clientOnly bool
	var jsonOut bool
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Show full gt version and environment information",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			return client.RunVersion(cmd.Context(), env, clientOnly, jsonOut || gf.jsonOut)
		},
	}

	cmd.Flags().BoolVar(&clientOnly, "client", false, "Only print client version (offline mode)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output in JSON format")
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newNodesCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var showAll bool
	var jsonOut bool
	var formatStr string
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "List registered agent hosts connected to the target Hub",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			f := formatStr
			if f == "" {
				f = gf.format
			}
			return client.RunNodes(cmd.Context(), env, showAll, jsonOut || gf.jsonOut, f)
		},
	}

	cmd.Flags().BoolVarP(&showAll, "all", "a", false, "Include offline hosts")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output in JSON format")
	cmd.Flags().StringVar(&formatStr, "format", "", "Format output with Docker/Go template")
	addConnectionFlags(cmd, &srv, &key, &ctxName)

	var pruneJSON bool
	var pruneSrv, pruneKey, pruneCtx string
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Prune offline nodes from the target Hub",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, pruneSrv, pruneKey, pruneCtx, stdin, stdout, stderr)
			return client.RunNodesPrune(cmd.Context(), env, pruneJSON || gf.jsonOut)
		},
	}
	pruneCmd.Flags().BoolVar(&pruneJSON, "json", false, "Output in JSON format")
	addConnectionFlags(pruneCmd, &pruneSrv, &pruneKey, &pruneCtx)

	cmd.AddCommand(pruneCmd)
	return cmd
}

func newPsCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var showAll bool
	var jsonOut bool
	var formatStr string
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List connected hosts on the target Hub",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			f := formatStr
			if f == "" {
				f = gf.format
			}
			return client.RunNodes(cmd.Context(), env, showAll, jsonOut || gf.jsonOut, f)
		},
	}

	cmd.Flags().BoolVarP(&showAll, "all", "a", false, "Include offline hosts")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output in JSON format")
	cmd.Flags().StringVar(&formatStr, "format", "", "Format output template")
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newExecCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{
		Use:                "exec [OPTIONS] <host> <command...>",
		Short:              "Execute a command on a remote host",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
				return cmd.Help()
			}
			var cliServer, cliKey, cliContext string
			var jsonOut bool
			cleanArgs := make([]string, 0, len(args))
			hostFound := false

			for i := 0; i < len(args); i++ {
				a := args[i]
				if hostFound {
					cleanArgs = append(cleanArgs, a)
					continue
				}
				if a == "--" {
					cleanArgs = append(cleanArgs, a)
					hostFound = true
					continue
				}
				switch {
				case a == "-s" || a == "--server":
					if i+1 < len(args) {
						i++
						cliServer = args[i]
					}
				case strings.HasPrefix(a, "--server="):
					cliServer = a[9:]
				case a == "-k" || a == "--key":
					if i+1 < len(args) {
						i++
						cliKey = args[i]
					}
				case strings.HasPrefix(a, "--key="):
					cliKey = a[6:]
				case a == "-c" || a == "--context":
					if i+1 < len(args) {
						i++
						cliContext = args[i]
					}
				case strings.HasPrefix(a, "--context="):
					cliContext = a[10:]
				case a == "-w" || a == "--workdir" || a == "--cwd" || a == "--timeout" || a == "--poll-interval" || a == "-e" || a == "--env":
					cleanArgs = append(cleanArgs, a)
					if i+1 < len(args) {
						i++
						cleanArgs = append(cleanArgs, args[i])
					}
				case a == "--json":
					jsonOut = true
				default:
					if !strings.HasPrefix(a, "-") {
						hostFound = true
					}
					cleanArgs = append(cleanArgs, a)
				}
			}

			env := newClientEnv(gf, cliServer, cliKey, cliContext, stdin, stdout, stderr)
			return client.RunExec(cmd.Context(), env, cleanArgs, jsonOut || gf.jsonOut)
		},
	}
	return cmd
}

func newCpCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var srv, key, ctxName string
	cmd := &cobra.Command{
		Use:   "cp <src> <dest>",
		Short: "Copy files between local filesystem and remote host",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			return client.RunCp(cmd.Context(), env, args)
		},
	}
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newForwardCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var bind string
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "forward <node> <mappings...>",
		Short: "Forward local port(s) to a remote node or target service",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			return client.RunForward(ctx, env, args[0], args[1:], bind)
		},
	}
	cmd.Flags().StringVarP(&bind, "bind", "b", "127.0.0.1", "Local bind IP address")
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newProxyCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var port int
	var bind string
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "proxy <node>",
		Short: "Start a local HTTP/HTTPS forward proxy routing through a remote node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			return client.RunProxy(ctx, env, args[0], port, bind)
		},
	}
	cmd.Flags().IntVarP(&port, "port", "p", 1080, "Local proxy port")
	cmd.Flags().StringVarP(&bind, "bind", "b", "127.0.0.1", "Local bind IP address")
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newSpeedtestCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var sizeMB float64
	var pings int
	var targets []string
	var jsonOut bool
	var srv, key, ctxName string

	cmd := &cobra.Command{
		Use:   "speedtest <node>",
		Short: "Benchmark network latency, jitter, bandwidth, and outbound connectivity to an agent node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			return client.RunSpeedtest(cmd.Context(), env, args[0], sizeMB, pings, targets, jsonOut || gf.jsonOut)
		},
	}
	cmd.Flags().Float64Var(&sizeMB, "size", 16, "Payload size in MB for download/upload speedtest")
	cmd.Flags().IntVar(&pings, "pings", 5, "Number of ping samples for latency/jitter benchmark")
	cmd.Flags().StringArrayVar(&targets, "target", nil, "Outbound URL targets to probe (can specify multiple)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output in JSON format")
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newTaskCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	taskCmd := &cobra.Command{
		Use:   "task",
		Short: "Manage remote execution tasks",
	}

	var lsJSON bool
	var lsFormat, lsSrv, lsKey, lsCtx string
	lsCmd := &cobra.Command{
		Use:     "ls <node>",
		Aliases: []string{"list"},
		Short:   "List recent tasks on a host",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, lsSrv, lsKey, lsCtx, stdin, stdout, stderr)
			f := lsFormat
			if f == "" {
				f = gf.format
			}
			return client.RunTaskList(cmd.Context(), env, args[0], lsJSON || gf.jsonOut, f)
		},
	}
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "Output in JSON format")
	lsCmd.Flags().StringVar(&lsFormat, "format", "", "Format output template")
	addConnectionFlags(lsCmd, &lsSrv, &lsKey, &lsCtx)

	var logsFollow, logsJSON bool
	var logsPollMs int
	var logsSrv, logsKey, logsCtx string
	logsCmd := &cobra.Command{
		Use:   "logs <node> [taskId]",
		Short: "View or follow task execution logs",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var stop context.CancelFunc
			if logsFollow {
				ctx, stop = signalContext(ctx)
				defer stop()
			}
			taskID := ""
			if len(args) > 1 {
				taskID = args[1]
			}
			env := newClientEnv(gf, logsSrv, logsKey, logsCtx, stdin, stdout, stderr)
			return client.RunTaskLogs(ctx, env, args[0], taskID, logsFollow, time.Duration(logsPollMs)*time.Millisecond, logsJSON || gf.jsonOut)
		},
	}
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "Follow logs")
	logsCmd.Flags().IntVar(&logsPollMs, "poll-interval", 500, "Polling interval in ms")
	logsCmd.Flags().BoolVar(&logsJSON, "json", false, "Output in JSON format")
	addConnectionFlags(logsCmd, &logsSrv, &logsKey, &logsCtx)

	var killSig string
	var killJSON bool
	var killSrv, killKey, killCtx string
	killCmd := &cobra.Command{
		Use:   "kill <node> <taskId>",
		Short: "Terminate a running task on a remote node",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, killSrv, killKey, killCtx, stdin, stdout, stderr)
			return client.RunTaskKill(cmd.Context(), env, args[0], args[1], killSig, killJSON || gf.jsonOut)
		},
	}
	killCmd.Flags().StringVar(&killSig, "signal", "SIGTERM", "Signal to send")
	killCmd.Flags().BoolVar(&killJSON, "json", false, "Output in JSON format")
	addConnectionFlags(killCmd, &killSrv, &killKey, &killCtx)

	taskCmd.AddCommand(lsCmd, logsCmd, killCmd)
	return taskCmd
}

func newCronCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	cronCmd := &cobra.Command{
		Use:   "cron",
		Short: "Manage distributed agent cron scheduling jobs",
	}

	var lsJSON bool
	var lsFormat, lsSrv, lsKey, lsCtx string
	lsCmd := &cobra.Command{
		Use:     "ls <node>",
		Aliases: []string{"list"},
		Short:   "List scheduled cron jobs on a node",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, lsSrv, lsKey, lsCtx, stdin, stdout, stderr)
			f := lsFormat
			if f == "" {
				f = gf.format
			}
			return client.RunCronList(cmd.Context(), env, args[0], lsJSON || gf.jsonOut, f)
		},
	}
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "Output in JSON format")
	lsCmd.Flags().StringVar(&lsFormat, "format", "", "Format output template")
	addConnectionFlags(lsCmd, &lsSrv, &lsKey, &lsCtx)

	var addOpts client.CronAddOpts
	var addSrv, addKey, addCtx string
	addCmd := &cobra.Command{
		Use:   "add <node>",
		Short: "Add a new scheduled cron job to a node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			addOpts.Node = args[0]
			env := newClientEnv(gf, addSrv, addKey, addCtx, stdin, stdout, stderr)
			return client.RunCronAdd(cmd.Context(), env, addOpts)
		},
	}
	addCmd.Flags().StringVarP(&addOpts.Name, "name", "n", "", "Job name")
	addCmd.Flags().StringVar(&addOpts.Expr, "cron", "", `Standard 5-part cron expression (e.g. "0 2 * * *")`)
	addCmd.Flags().StringVar(&addOpts.Cmd, "cmd", "", "Shell command to execute")
	addCmd.Flags().StringVar(&addOpts.Script, "script", "", "Hub hosted script name to execute")
	addCmd.Flags().StringSliceVar(&addOpts.Args, "args", nil, "Script arguments")
	addCmd.Flags().StringVarP(&addOpts.Workdir, "cwd", "w", "", "Working directory on remote host")
	addCmd.Flags().IntVar(&addOpts.TimeoutMs, "timeout", 0, "Execution timeout in ms")
	addCmd.Flags().StringVar(&addOpts.Concurrency, "concurrency", "forbid", "Concurrency policy: forbid or allow")
	addCmd.Flags().BoolVar(&addOpts.Paused, "paused", false, "Create job in paused status")
	addConnectionFlags(addCmd, &addSrv, &addKey, &addCtx)

	var rmSrv, rmKey, rmCtx string
	rmCmd := &cobra.Command{
		Use:     "rm <node> <jobId>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a scheduled cron job from a node",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, rmSrv, rmKey, rmCtx, stdin, stdout, stderr)
			return client.RunCronDelete(cmd.Context(), env, args[0], args[1])
		},
	}
	addConnectionFlags(rmCmd, &rmSrv, &rmKey, &rmCtx)

	var pauseSrv, pauseKey, pauseCtx string
	pauseCmd := &cobra.Command{
		Use:   "pause <node> <jobId>",
		Short: "Pause a scheduled cron job on a node",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, pauseSrv, pauseKey, pauseCtx, stdin, stdout, stderr)
			return client.RunCronUpdateStatus(cmd.Context(), env, args[0], args[1], "paused")
		},
	}
	addConnectionFlags(pauseCmd, &pauseSrv, &pauseKey, &pauseCtx)

	var resumeSrv, resumeKey, resumeCtx string
	resumeCmd := &cobra.Command{
		Use:   "resume <node> <jobId>",
		Short: "Resume a paused cron job on a node",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, resumeSrv, resumeKey, resumeCtx, stdin, stdout, stderr)
			return client.RunCronUpdateStatus(cmd.Context(), env, args[0], args[1], "active")
		},
	}
	addConnectionFlags(resumeCmd, &resumeSrv, &resumeKey, &resumeCtx)

	var runSrv, runKey, runCtx string
	runCmd := &cobra.Command{
		Use:   "run <node> <jobId>",
		Short: "Trigger immediate execution of a cron job on a node",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, runSrv, runKey, runCtx, stdin, stdout, stderr)
			return client.RunCronRun(cmd.Context(), env, args[0], args[1])
		},
	}
	addConnectionFlags(runCmd, &runSrv, &runKey, &runCtx)

	var logsFollow bool
	var logsPollMs int
	var logsSrv, logsKey, logsCtx string
	logsCmd := &cobra.Command{
		Use:   "logs <node> <jobId>",
		Short: "View execution logs of a cron job on a node",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var stop context.CancelFunc
			if logsFollow {
				ctx, stop = signalContext(ctx)
				defer stop()
			}
			env := newClientEnv(gf, logsSrv, logsKey, logsCtx, stdin, stdout, stderr)
			return client.RunCronLogs(ctx, env, args[0], args[1], logsFollow, time.Duration(logsPollMs)*time.Millisecond)
		},
	}
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "Follow logs")
	logsCmd.Flags().IntVar(&logsPollMs, "poll-interval", 500, "Polling interval in ms")
	addConnectionFlags(logsCmd, &logsSrv, &logsKey, &logsCtx)

	cronCmd.AddCommand(lsCmd, addCmd, rmCmd, pauseCmd, resumeCmd, runCmd, logsCmd)
	return cronCmd
}

func newAgentCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	agentCmd := &cobra.Command{
		Use:   "agent",
		Short: "Manage local machine reverse agent daemon lifecycle",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	nameCmd := &cobra.Command{
		Use:   "name [newName]",
		Short: "View or set the agent node name for this machine",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			newName := ""
			if len(args) > 0 {
				newName = args[0]
			}
			env := newClientEnv(gf, "", "", "", stdin, stdout, stderr)
			return client.RunAgentName(env, newName)
		},
	}

	buildStartCmd := func(use, short string, isRestart bool) *cobra.Command {
		var srv, key, ctxName, hostID, permMode, workspace string
		var noProxy, internalDaemon, detach bool
		cmd := &cobra.Command{
			Use:   use,
			Short: short,
			RunE: func(cmd *cobra.Command, args []string) error {
				agent.IgnoreSIGHUP()
				eff := resolveEffective(gf, srv, key, ctxName)
				if eff.Server == "" || eff.Key == "" {
					return &client.ExitError{
						Code: 1,
						Msg:  "Error: No authenticated server found. Please run 'gt auth login <server> <key>' first.",
					}
				}
				store := config.DefaultStore()
				dm := agent.NewDaemonManager(store)

				if internalDaemon {
					ctx, stop := signalContext(cmd.Context())
					defer stop()
					return agent.RunDaemon(ctx, agent.DaemonStartOpts{
						Server:         eff.Server,
						Key:            eff.Key,
						Context:        eff.Context,
						HostID:         hostID,
						PermissionMode: permMode,
						Workspace:      workspace,
						NoProxy:        noProxy,
						InternalDaemon: true,
						Store:          store,
						Stdout:         stdout,
						Stderr:         stderr,
					})
				}

				var replacePID int
				cur := dm.GetStatus()
				cliVer := version.Get().Version
				if isRestart {
					if cur.Running && cur.PID > 0 {
						replacePID = cur.PID
					}
				} else if cur.Running && cur.PID > 0 {
					if cur.Version == "" || cur.Version != cliVer {
						oldVer := cur.Version
						if oldVer == "" {
							oldVer = "legacy"
						}
						fmt.Fprintf(stdout, "[Agent] Active agent daemon is running outdated version (%s). Upgrading to current CLI version (%s)...\n", oldVer, cliVer)
						replacePID = cur.PID
					} else {
						return &client.ExitError{
							Code: 1,
							Msg:  fmt.Sprintf("Error: Agent daemon is already running (PID: %d). Use 'gt agent stop' or 'gt agent restart'.", cur.PID),
						}
					}
				}

				_ = detach // Background daemon is default for start/restart
				pid, err := agent.StartDaemonBackground(agent.DaemonStartOpts{
					Server:         eff.Server,
					Key:            eff.Key,
					Context:        eff.Context,
					HostID:         hostID,
					PermissionMode: permMode,
					Workspace:      workspace,
					NoProxy:        noProxy,
					ReplacePID:     replacePID,
					Store:          store,
					Stdout:         stdout,
					Stderr:         stderr,
				})
				if err != nil {
					return &client.ExitError{Code: 1, Msg: fmt.Sprintf("Error: Failed to start agent daemon: %v", err)}
				}
				hostName := store.ResolveAgentName(currentEnvMap()).Name
				fmt.Fprintf(stdout, "Agent started in background (PID: %d, Host: %s)\n", pid, hostName)
				fmt.Fprintf(stdout, "Logs: %s\n", dm.LogFile())
				fmt.Fprintln(stdout, "Run 'gt agent logs -f' to follow logs.")
				fmt.Fprintln(stdout, "Run 'gt agent stop' to stop agent.")
				return nil
			},
		}
		addConnectionFlags(cmd, &srv, &key, &ctxName)
		cmd.Flags().StringVarP(&permMode, "permission-mode", "p", "", "File access permission mode (default or bypass)")
		cmd.Flags().StringVarP(&workspace, "workspace", "w", "", "Restrict file access to workspace directory")
		cmd.Flags().BoolVar(&noProxy, "no-proxy", false, "Disable HTTP/TCP reverse proxy tunneling")
		cmd.Flags().BoolVar(&internalDaemon, "internal-daemon", false, "Internal flag for background daemon execution")
		_ = cmd.Flags().MarkHidden("internal-daemon")
		cmd.Flags().StringVar(&hostID, "host-id", "", "Explicit host ID override")
		cmd.Flags().BoolVarP(&detach, "detach", "d", true, "Run agent daemon in background")
		return cmd
	}

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the running local agent daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			dm := agent.NewDaemonManager(config.DefaultStore())
			msg, err := dm.Stop()
			if err != nil {
				return &client.ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
			}
			fmt.Fprintln(stdout, msg)
			return nil
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Display local agent daemon running status",
		RunE: func(cmd *cobra.Command, args []string) error {
			dm := agent.NewDaemonManager(config.DefaultStore())
			dm.PrintStatus(stdout)
			return nil
		},
	}

	var logLines int
	var logFollow bool
	logsCmd := &cobra.Command{
		Use:   "logs",
		Short: "View local agent daemon logs",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var stop context.CancelFunc
			if logFollow {
				ctx, stop = signalContext(ctx)
				defer stop()
			}
			dm := agent.NewDaemonManager(config.DefaultStore())
			return dm.TailLogs(ctx, stdout, logLines, logFollow)
		},
	}
	logsCmd.Flags().IntVarP(&logLines, "lines", "n", 50, "Number of lines to display")
	logsCmd.Flags().BoolVarP(&logFollow, "follow", "f", false, "Follow log output")

	agentCmd.AddCommand(
		buildStartCmd("start", "Start the local agent daemon in background", false),
		stopCmd,
		buildStartCmd("restart", "Restart the local agent daemon", true),
		statusCmd,
		logsCmd,
		nameCmd,
	)
	return agentCmd
}

func newAuthCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Authentication lifecycle commands",
	}

	var loginSrv, loginKey, loginCtx string
	loginCmd := &cobra.Command{
		Use:   "login [server] [key]",
		Short: "Probe and authenticate against the target Hub",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, loginSrv, loginKey, loginCtx, stdin, stdout, stderr)
			if loginCtx != "" {
				env.Context = loginCtx
			}
			return client.RunAuthLogin(cmd.Context(), env, args)
		},
	}
	addConnectionFlags(loginCmd, &loginSrv, &loginKey, &loginCtx)

	var statusSrv, statusKey, statusCtx string
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Display authentication status",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, statusSrv, statusKey, statusCtx, stdin, stdout, stderr)
			return client.RunAuthStatus(cmd.Context(), env)
		},
	}
	addConnectionFlags(statusCmd, &statusSrv, &statusKey, &statusCtx)

	var logoutAll bool
	logoutCmd := &cobra.Command{
		Use:   "logout",
		Short: "Remove stored credentials",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, "", "", "", stdin, stdout, stderr)
			return client.RunAuthLogout(env, logoutAll)
		},
	}
	logoutCmd.Flags().BoolVar(&logoutAll, "all", false, "Log out of all contexts")

	authCmd.AddCommand(loginCmd, statusCmd, logoutCmd)
	return authCmd
}

func newLoginCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var srv, key, ctxName string
	cmd := &cobra.Command{
		Use:   "login [server] [key]",
		Short: "Verify and save admin credentials",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, srv, key, ctxName, stdin, stdout, stderr)
			if ctxName != "" {
				env.Context = ctxName
			}
			return client.RunAuthLogin(cmd.Context(), env, args)
		},
	}
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newLogoutCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove stored credentials",
		RunE: func(cmd *cobra.Command, args []string) error {
			env := newClientEnv(gf, "", "", "", stdin, stdout, stderr)
			return client.RunAuthLogout(env, false)
		},
	}
}

func newConfigCmd(gf *globalFlags, stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	configCmd := &cobra.Command{
		Use:   "config",
		Short: "Manage client contexts and configuration",
	}

	getContextsCmd := &cobra.Command{
		Use:   "get-contexts",
		Short: "List all stored contexts",
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigGetContexts(newClientEnv(gf, "", "", "", stdin, stdout, stderr))
		},
	}

	currentContextCmd := &cobra.Command{
		Use:   "current-context",
		Short: "Print active context name",
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigCurrentContext(newClientEnv(gf, "", "", "", stdin, stdout, stderr))
		},
	}

	useContextCmd := &cobra.Command{
		Use:   "use-context <name>",
		Short: "Switch active context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigUseContext(newClientEnv(gf, "", "", "", stdin, stdout, stderr), args[0])
		},
	}

	var setSrv, setKey string
	setContextCmd := &cobra.Command{
		Use:   "set-context <name>",
		Short: "Create or update a named context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var srvPtr, keyPtr *string
			if cmd.Flags().Changed("server") {
				srvPtr = &setSrv
			}
			if cmd.Flags().Changed("key") {
				keyPtr = &setKey
			}
			return client.RunConfigSetContext(newClientEnv(gf, "", "", "", stdin, stdout, stderr), args[0], srvPtr, keyPtr)
		},
	}
	setContextCmd.Flags().StringVarP(&setSrv, "server", "s", "", "Target Hub server URL")
	setContextCmd.Flags().StringVarP(&setKey, "key", "k", "", "Target Hub secret key")

	deleteContextCmd := &cobra.Command{
		Use:   "delete-context <name>",
		Short: "Delete a named context",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigDeleteContext(newClientEnv(gf, "", "", "", stdin, stdout, stderr), args[0])
		},
	}

	var viewRaw bool
	viewCmd := &cobra.Command{
		Use:   "view",
		Short: "Display entire configuration in JSON format",
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigView(newClientEnv(gf, "", "", "", stdin, stdout, stderr), viewRaw)
		},
	}
	viewCmd.Flags().BoolVar(&viewRaw, "raw", false, "Show unmasked secret keys")

	var listSrv string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List configuration settings (legacy format)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return client.RunConfigList(newClientEnv(gf, listSrv, "", "", stdin, stdout, stderr))
		},
	}
	listCmd.Flags().StringVarP(&listSrv, "server", "s", "", "Hub server URL")

	configCmd.AddCommand(
		getContextsCmd,
		currentContextCmd,
		useContextCmd,
		setContextCmd,
		deleteContextCmd,
		viewCmd,
		listCmd,
	)
	return configCmd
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
	addConnectionFlags(cmd, &srv, &key, &ctxName)
	return cmd
}

func newHubCmd() *cobra.Command {
	var host string
	var port int
	var key string
	var noUI bool
	var noLocalAgent bool
	var logLevel string
	var timeZone string

	cmd := &cobra.Command{
		Use:     "hub",
		Aliases: []string{"server"},
		Short:   "Start the gt-hub central WebSocket Hub and WebTerminal server",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := config.LoadHubConfig(os.Getenv)
			if cmd.Flags().Changed("host") {
				cfg.Host = host
			}
			if cmd.Flags().Changed("port") {
				cfg.Port = port
			}
			if cmd.Flags().Changed("key") {
				cfg.AdminSecretKey = key
			}
			if cmd.Flags().Changed("no-ui") {
				cfg.EnableUI = !noUI
			}
			if cmd.Flags().Changed("no-local-agent") {
				cfg.LocalAgentEnabled = !noLocalAgent
			}
			if cmd.Flags().Changed("log-level") {
				cfg.LogLevel = logLevel
			}
			if cmd.Flags().Changed("time-zone") {
				cfg.TimeZone = timeZone
			}

			if err := server.ValidateSecurityConfig(cfg.AdminSecretKey); err != nil {
				fmt.Fprintf(os.Stderr, "[Security] FATAL: %v\n", err)
				return err
			}
			srv := server.New(cfg)
			ctx, stop := signalContext(cmd.Context())
			defer stop()
			return srv.ListenAndServe(ctx)
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "Bind host address (default: env GT_HOST or 0.0.0.0)")
	cmd.Flags().IntVarP(&port, "port", "p", 0, "Listen port (default: env PORT or 8000)")
	cmd.Flags().StringVarP(&key, "key", "k", "", "Admin secret key (default: env ADMIN_SECRET_KEY / GT_KEY)")
	cmd.Flags().BoolVar(&noUI, "no-ui", false, "Disable Web UI static hosting")
	cmd.Flags().BoolVar(&noLocalAgent, "no-local-agent", false, "Disable embedded local agent connection")
	cmd.Flags().StringVar(&logLevel, "log-level", "", "Log level (default: env LOG_LEVEL or info)")
	cmd.Flags().StringVar(&timeZone, "time-zone", "", "Server timezone (default: env TIME_ZONE / TZ or Asia/Shanghai)")

	return cmd
}

func main() {
	root := newRootCmd(os.Stdin, os.Stdout, os.Stderr)
	if err := root.Execute(); err != nil {
		if msg := err.Error(); msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
		os.Exit(client.ExitCode(err))
	}
}
