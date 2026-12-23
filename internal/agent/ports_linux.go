//go:build linux

package agent

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ssProcRe = regexp.MustCompile(`users:\(\("([^"]+)",pid=(\d+)`)

func ListListeningPorts() []ListeningPortInfo {
	var discovered []ListeningPortInfo

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "ss", "-tlnp").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if !strings.Contains(line, "LISTEN") {
				continue
			}
			parts := strings.Fields(strings.TrimSpace(line))
			if len(parts) < 4 {
				continue
			}
			localPart := parts[3]
			lastColon := strings.LastIndexByte(localPart, ':')
			if lastColon == -1 {
				continue
			}
			addr := localPart[:lastColon]
			addr = strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
			if addr == "*" {
				addr = "0.0.0.0"
			}
			port, err := strconv.Atoi(localPart[lastColon+1:])
			if err != nil || port < 1 || port > 65535 {
				continue
			}
			info := ListeningPortInfo{Port: port, Address: addr}
			if m := ssProcRe.FindStringSubmatch(line); len(m) == 3 {
				info.Process = m[1]
				if pid, pErr := strconv.Atoi(m[2]); pErr == nil {
					info.PID = pid
				}
			}
			discovered = append(discovered, info)
		}
	}

	if raw, err := os.ReadFile("/proc/net/tcp"); err == nil {
		discovered = append(discovered, ParseProcNetTCP(string(raw), false)...)
	}
	if raw, err := os.ReadFile("/proc/net/tcp6"); err == nil {
		discovered = append(discovered, ParseProcNetTCP(string(raw), true)...)
	}

	return deduplicateAndSortPorts(discovered)
}
