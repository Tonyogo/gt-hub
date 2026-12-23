package client

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

func RunConfigGetContexts(c *ClientEnv) error {
	streams := c.streams()
	store := c.store()

	current, err := store.GetCurrentContext()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	contexts, err := store.GetContexts()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	fmt.Fprintln(streams.Out, padRight("CURRENT", 10)+padRight("NAME", 20)+padRight("SERVER", 35)+"KEY")
	fmt.Fprintln(streams.Out, strings.Repeat("-", 75))

	names := make([]string, 0, len(contexts))
	for name := range contexts {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		cfg := contexts[name]
		isCur := ""
		if name == current {
			isCur = "*"
		}
		maskedKey := "<not set>"
		if cfg.Key != "" {
			maskedKey = "******"
		}
		fmt.Fprintln(streams.Out, padRight(isCur, 10)+padRight(name, 20)+padRight(cfg.Server, 35)+maskedKey)
	}
	return nil
}

func RunConfigCurrentContext(c *ClientEnv) error {
	streams := c.streams()
	cur, err := c.store().GetCurrentContext()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	fmt.Fprintln(streams.Out, cur)
	return nil
}

func RunConfigUseContext(c *ClientEnv, name string) error {
	streams := c.streams()
	if err := c.store().UseContext(name); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	fmt.Fprintf(streams.Out, "Switched to context \"%s\".\n", name)
	return nil
}

func RunConfigSetContext(c *ClientEnv, name string, server, key *string) error {
	streams := c.streams()
	if err := c.store().SetContext(name, server, key); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	fmt.Fprintf(streams.Out, "Context \"%s\" updated.\n", name)
	return nil
}

func RunConfigDeleteContext(c *ClientEnv, name string) error {
	streams := c.streams()
	resetDefault, err := c.store().DeleteContext(name)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if resetDefault {
		fmt.Fprintln(streams.Out, `Reset context "default" to default settings.`)
	} else {
		fmt.Fprintf(streams.Out, "Deleted context \"%s\".\n", name)
	}
	return nil
}

func RunConfigView(c *ClientEnv, raw bool) error {
	streams := c.streams()
	data, err := c.store().Load()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}

	view := make(map[string]any, len(data))
	for k, v := range data {
		view[k] = v
	}

	if !raw {
		if ctxs, ok := data["contexts"].(map[string]any); ok {
			sanitized := make(map[string]any, len(ctxs))
			for name, entry := range ctxs {
				if m, ok := entry.(map[string]any); ok {
					srv, _ := m["server"].(string)
					keyStr, _ := m["key"].(string)
					masked := ""
					if keyStr != "" {
						masked = "******"
					}
					sanitized[name] = map[string]any{
						"server": srv,
						"key":    masked,
					}
				}
			}
			view["contexts"] = sanitized
		}
		if kStr, ok := view["key"].(string); ok && kStr != "" {
			view["key"] = "******"
		}
	}

	enc := json.NewEncoder(streams.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(view)
}

func RunConfigList(c *ClientEnv) error {
	streams := c.streams()
	stored, err := c.store().Load()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	mask := func(s string) string {
		if s == "" {
			return ""
		}
		if len(s) <= 3 {
			return "***"
		}
		return s[:3] + "***"
	}

	serverVal := c.Server
	if s, ok := stored["server"].(string); ok {
		serverVal = s
	}
	keyVal := ""
	if k, ok := stored["key"].(string); ok {
		keyVal = mask(k)
	}

	fmt.Fprintf(streams.Out, "server = %q\n", serverVal)
	fmt.Fprintf(streams.Out, "key    = %q\n", keyVal)

	var extraKeys []string
	for k := range stored {
		if k != "server" && k != "key" && k != "contexts" && k != "currentContext" && k != "machineId" {
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		fmt.Fprintf(streams.Out, "%s = \"%v\"\n", padRight(k, 6), stored[k])
	}
	return nil
}

func RunAgentName(c *ClientEnv, newName string) error {
	streams := c.streams()
	store := c.store()

	if strings.TrimSpace(newName) == "" {
		envMap := map[string]string{
			"GT_AGENT_NAME": os.Getenv("GT_AGENT_NAME"),
		}
		res := store.ResolveAgentName(envMap)
		fmt.Fprintf(streams.Out, "%s (%s)\n", res.Name, res.Source)
		return nil
	}

	if err := store.SetAgentName(newName); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	updated, err := store.GetAgentName()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	fmt.Fprintf(streams.Out, "✓ Agent name set to %q. Run 'gt agent restart' to apply changes if running.\n", updated)
	return nil
}
