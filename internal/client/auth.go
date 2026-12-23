package client

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

func RunAuthLogin(ctx context.Context, c *ClientEnv, subArgs []string) error {
	streams := c.streams()
	store := c.store()

	targetServer := c.Server
	targetKey := c.Key

	if len(subArgs) >= 2 {
		targetServer = subArgs[0]
		targetKey = subArgs[1]
	} else if len(subArgs) == 1 {
		if strings.HasPrefix(subArgs[0], "http://") || strings.HasPrefix(subArgs[0], "https://") {
			targetServer = subArgs[0]
		} else {
			targetKey = subArgs[0]
		}
	}

	eff, err := store.GetEffectiveConfig(targetServer, targetKey, c.Context, nil)
	if err == nil {
		if targetServer == "" {
			targetServer = eff.Server
		}
		if targetKey == "" {
			targetKey = eff.Key
		}
	}
	targetContext := c.Context
	if targetContext == "" {
		targetContext = eff.Context
	}
	if targetContext == "" {
		targetContext = "default"
	}

	if targetKey == "" {
		return &ExitError{Code: 1, Msg: "Error: Missing secret key. Usage: gt auth login [server] [key]"}
	}

	targetServer = strings.TrimRight(targetServer, "/")
	probeEnv := &ClientEnv{
		Server:     targetServer,
		Key:        targetKey,
		HTTPClient: c.HTTPClient,
	}

	res, err := probeEnv.Request(ctx, http.MethodGet, "/api/auth/status", nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Authentication failed: Failed to connect to %s: %v", targetServer, err)}
	}
	if res.Status == http.StatusNotFound {
		res, err = probeEnv.Request(ctx, http.MethodGet, "/api/terminal/hosts", nil)
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Authentication failed: Failed to connect to %s: %v", targetServer, err)}
		}
	}

	isOK := false
	if res.Status == http.StatusOK && res.Data != nil {
		if auth, ok := res.Data["authenticated"].(bool); ok && auth {
			isOK = true
		} else if authReq, ok := res.Data["authRequired"].(bool); ok && !authReq {
			isOK = true
		} else if _, hasHosts := res.Data["hosts"]; hasHosts {
			isOK = true
		}
	}

	if !isOK {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Authentication failed: Invalid secret key for %s", targetServer)}
	}

	if err := store.SetContext(targetContext, &targetServer, &targetKey); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to save context: %v", err)}
	}
	if err := store.UseContext(targetContext); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to activate context: %v", err)}
	}
	data, err := store.Load()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to load config: %v", err)}
	}
	data["server"] = targetServer
	data["key"] = targetKey
	if err := store.Save(data); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to save config: %v", err)}
	}

	fmt.Fprintf(streams.Out, "Successfully verified and logged in to %s\n", targetServer)
	fmt.Fprintf(streams.Out, "Context \"%s\" is now active.\n", targetContext)
	return nil
}

func RunAuthStatus(ctx context.Context, c *ClientEnv) error {
	streams := c.streams()
	store := c.store()

	eff, err := store.GetEffectiveConfig(c.Server, c.Key, c.Context, nil)
	if err != nil {
		eff.Server = c.Server
		eff.Key = c.Key
		eff.Context = c.Context
	}
	if eff.Context == "" {
		eff.Context = "default"
	}

	masked := "<not set>"
	if eff.Key != "" {
		masked = "******"
	}
	fmt.Fprintf(streams.Out, "Active Context : %s\n", eff.Context)
	fmt.Fprintf(streams.Out, "Target Hub     : %s\n", eff.Server)
	fmt.Fprintf(streams.Out, "Secret Key     : %s\n", masked)

	probeEnv := &ClientEnv{
		Server:     eff.Server,
		Key:        eff.Key,
		HTTPClient: c.HTTPClient,
	}
	res, err := probeEnv.Request(ctx, http.MethodGet, "/api/auth/status", nil)
	if err == nil && res.Status == http.StatusNotFound {
		res, err = probeEnv.Request(ctx, http.MethodGet, "/api/terminal/hosts", nil)
	}
	if err != nil {
		fmt.Fprintf(streams.Out, "Connection     : Unreachable (%v)\n", err)
		return nil
	}
	authExplicitFalse := false
	if res.Data != nil {
		if auth, ok := res.Data["authenticated"].(bool); ok && !auth {
			authExplicitFalse = true
		}
	}
	if res.Status == http.StatusOK && !authExplicitFalse {
		fmt.Fprintln(streams.Out, "Connection     : Connected (HTTP 200 OK)")
	} else {
		fmt.Fprintf(streams.Out, "Connection     : Failed (HTTP %d)\n", res.Status)
	}
	return nil
}

func RunAuthLogout(c *ClientEnv, all bool) error {
	streams := c.streams()
	store := c.store()
	emptyKey := ""

	if all {
		contexts, err := store.GetContexts()
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
		}
		for name := range contexts {
			if err := store.SetContext(name, nil, &emptyKey); err != nil {
				return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
			}
		}
		data, err := store.Load()
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
		}
		delete(data, "key")
		if err := store.Save(data); err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
		}
		fmt.Fprintln(streams.Out, "Successfully logged out of all contexts.")
		return nil
	}

	current, err := store.GetCurrentContext()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if err := store.SetContext(current, nil, &emptyKey); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	data, err := store.Load()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	delete(data, "key")
	if err := store.Save(data); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	fmt.Fprintf(streams.Out, "Successfully logged out of context \"%s\".\n", current)
	return nil
}
