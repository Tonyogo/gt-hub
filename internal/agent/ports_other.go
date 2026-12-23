//go:build !linux

package agent

import (
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var (
	lsofListenRe    = regexp.MustCompile(`TCP\s+([^:]+|\[[^\]]+\]):(\d+)\s+\(LISTEN\)`)
	netstatListenRe = regexp.MustCompile(`^\s*TCP\s+([^\s:]+|\[[^\]]+\]):(\d+)\s+\S+\s+LISTENING\s+(\d+)`)
)

func ListListeningPorts() []ListeningPortInfo {
	var discovered []ListeningPortInfo
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.CommandContext(ctx, "lsof", "-iTCP", "-sTCP:LISTEN", "-P", "-n").Output(); err == nil {
			lines := strings.Split(string(out), "\n")
			for i := 1; i < len(lines); i++ {
				line := strings.TrimSpace(lines[i])
				if line == "" || !strings.Contains(line, "(LISTEN)") {
					continue
				}
				parts := strings.Fields(line)
				if len(parts) < 9 {
					continue
				}
				m := lsofListenRe.FindStringSubmatch(line)
				if len(m) != 3 {
					continue
				}
				addr := strings.TrimSuffix(strings.TrimPrefix(m[1], "["), "]")
				if addr == "*" {
					addr = "0.0.0.0"
				}
				port, err := strconv.Atoi(m[2])
				if err != nil || port < 1 || port > 65535 {
					continue
				}
				pid, _ := strconv.Atoi(parts[1])
				discovered = append(discovered, ListeningPortInfo{
					Port:    port,
					Address: addr,
					PID:     pid,
					Process: parts[0],
				})
			}
		}
	case "windows":
		if out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "tcp").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				m := netstatListenRe.FindStringSubmatch(line)
				if len(m) != 4 {
					continue
				}
				addr := strings.TrimSuffix(strings.TrimPrefix(m[1], "["), "]")
				if addr == "*" {
					addr = "0.0.0.0"
				}
				port, err := strconv.Atoi(m[2])
				if err != nil || port < 1 || port > 65535 {
					continue
				}
				pid, _ := strconv.Atoi(m[3])
				discovered = append(discovered, ListeningPortInfo{
					Port:    port,
					Address: addr,
					PID:     pid,
				})
			}
		}
	}

	return deduplicateAndSortPorts(discovered)
}
