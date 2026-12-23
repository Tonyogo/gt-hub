package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/Tonyogo/gt-hub/internal/version"
)

func RunVersion(ctx context.Context, c *ClientEnv, clientOnly, jsonOut bool) error {
	streams := c.streams()
	clientInfo := version.Get()

	var serverInfo map[string]any
	var serverError string

	if !clientOnly {
		res, err := c.Request(ctx, http.MethodGet, "/api/terminal/version", nil)
		if err != nil {
			serverError = err.Error()
			if serverError == "" {
				serverError = "Unable to connect to Hub"
			}
		} else if res.Status == http.StatusOK && res.Data != nil && stringField(res.Data, "version") != "" {
			gitCommit := stringField(res.Data, "gitCommit")
			if gitCommit == "" {
				gitCommit = "unknown"
			}
			buildTime := stringField(res.Data, "buildTime")
			if buildTime == "" {
				buildTime = "unknown"
			}
			platform := stringField(res.Data, "platform")
			if platform == "" {
				platform = "unknown"
			}
			serverInfo = map[string]any{
				"url":       c.Server,
				"version":   stringField(res.Data, "version"),
				"gitCommit": gitCommit,
				"buildTime": buildTime,
				"platform":  platform,
			}
		} else {
			serverError = res.ErrorText()
		}
	}

	if jsonOut {
		out := map[string]any{
			"client": clientInfo,
		}
		if !clientOnly {
			if serverInfo != nil {
				out["server"] = serverInfo
			} else {
				out["server"] = map[string]any{
					"url":   c.Server,
					"error": serverError,
				}
			}
		}
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Fprintln(streams.Out, "Client:")
	fmt.Fprintf(streams.Out, "  Version:    %s\n", clientInfo.Version)
	fmt.Fprintf(streams.Out, "  Git Commit: %s\n", clientInfo.GitCommit)
	fmt.Fprintf(streams.Out, "  Build Time: %s\n", clientInfo.BuildTime)
	fmt.Fprintf(streams.Out, "  OS/Arch:    %s\n", clientInfo.Platform)

	if !clientOnly {
		fmt.Fprintln(streams.Out, "")
		fmt.Fprintf(streams.Out, "Server (%s):\n", c.Server)
		if serverInfo != nil {
			fmt.Fprintf(streams.Out, "  Version:    %s\n", serverInfo["version"])
			fmt.Fprintf(streams.Out, "  Git Commit: %s\n", serverInfo["gitCommit"])
			fmt.Fprintf(streams.Out, "  Build Time: %s\n", serverInfo["buildTime"])
			fmt.Fprintf(streams.Out, "  OS/Arch:    %s\n", serverInfo["platform"])
		} else {
			fmt.Fprintf(streams.Out, "  Error:      %s\n", serverError)
		}
	}

	return nil
}
