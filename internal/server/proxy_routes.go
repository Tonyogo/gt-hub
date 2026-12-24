package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Tonyogo/gt-hub/internal/terminal"
)

func validateProxyTargetHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "127.0.0.1", nil
	}
	if strings.ContainsAny(host, "/?#@\\ \t\r\n") {
		return "", fmt.Errorf("Invalid target host")
	}
	for i := 0; i < len(host); i++ {
		if host[i] < 0x20 || host[i] == 0x7f {
			return "", fmt.Errorf("Invalid target host")
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		inner := host[1 : len(host)-1]
		if ip := net.ParseIP(inner); ip != nil && ip.To4() == nil {
			return host, nil
		}
		return "", fmt.Errorf("Invalid bracketed IPv6 target host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "[" + host + "]", nil
		}
		return host, nil
	}
	if strings.ContainsAny(host, "[]") {
		return "", fmt.Errorf("Invalid target host")
	}
	return host, nil
}

func RegisterProxyRoutes(mux *http.ServeMux, s *Server) {
	wrap := func(h http.HandlerFunc) http.Handler {
		return s.auth.ProxyAuthMiddleware(h)
	}

	handlePorts := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		timeout := 10 * time.Second
		if raw := r.URL.Query().Get("timeout"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
		ports, status, err := s.proxyBridge.ListListeningPorts(r.Context(), hostID, timeout)
		if err != nil {
			if status <= 0 {
				status = http.StatusInternalServerError
			}
			writeJSON(w, status, map[string]any{"success": false, "error": err.Error()})
			return
		}
		if ports == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "ports": []any{}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "ports": ports})
	}

	handleEgress := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		refresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("refresh") == "true"
		info, status, err := s.proxyBridge.GetEgressIP(r.Context(), hostID, refresh)
		if err != nil || info == nil {
			if status <= 0 {
				status = http.StatusBadGateway
			}
			msg := "Failed to resolve egress IP"
			if err != nil {
				msg = err.Error()
			}
			writeJSON(w, status, map[string]any{"success": false, "error": msg})
			return
		}
		res := map[string]any{
			"success":   true,
			"ip":        info.IP,
			"source":    info.Source,
			"checkedAt": info.CheckedAt,
		}
		if info.Loc != "" {
			res["loc"] = info.Loc
		}
		if info.Colo != "" {
			res["colo"] = info.Colo
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleSpeedtestPing := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		timeout := 10 * time.Second
		if raw := r.URL.Query().Get("timeout"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
		rttMs, agentTs, status, err := s.proxyBridge.PingAgent(r.Context(), hostID, timeout)
		if err != nil {
			if status <= 0 {
				status = http.StatusInternalServerError
			}
			writeJSON(w, status, map[string]any{"success": false, "error": err.Error()})
			return
		}
		if agentTs == 0 {
			agentTs = time.Now().UnixMilli()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success":       true,
			"hubAgentRttMs": rttMs,
			"timestamp":     agentTs,
		})
	}

	handleSpeedtestDownload := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		sizeBytes := 16 * 1024 * 1024
		if raw := r.URL.Query().Get("bytes"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				sizeBytes = n
			}
		}
		s.proxyBridge.HandleHTTPProxyRequest(w, r, terminal.HTTPProxyOpts{
			HostID:    hostID,
			TargetURL: fmt.Sprintf("http://internal.speedtest/download?bytes=%d", sizeBytes),
			TimeoutMs: 120000,
		})
	}

	handleSpeedtestUpload := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		s.proxyBridge.HandleHTTPProxyRequest(w, r, terminal.HTTPProxyOpts{
			HostID:    hostID,
			TargetURL: "http://internal.speedtest/upload",
			TimeoutMs: 120000,
		})
	}

	handleSpeedtestProbe := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		var targets []string
		var timeout time.Duration
		if r.Body != nil {
			raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024*1024))
			var body struct {
				Targets   []string `json:"targets"`
				TimeoutMs int      `json:"timeoutMs"`
			}
			if err := json.Unmarshal(bytesTrimSpace(raw), &body); err == nil {
				targets = body.Targets
				if body.TimeoutMs > 0 {
					timeout = time.Duration(body.TimeoutMs) * time.Millisecond
				}
			}
		}
		results, status, err := s.proxyBridge.ProbeTargets(r.Context(), hostID, targets, timeout)
		if err != nil {
			if status <= 0 {
				status = http.StatusInternalServerError
			}
			writeJSON(w, status, map[string]any{"success": false, "error": err.Error()})
			return
		}
		if results == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "results": []any{}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "results": results})
	}

	handlePortProxy := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		portStr := r.PathValue("port")
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid target port number"})
			return
		}

		rest := strings.TrimLeft(r.PathValue("rest"), "/")
		subpath := "/" + rest

		targetHost := strings.TrimSpace(r.Header.Get("x-gt-target-host"))
		if targetHost == "" {
			targetHost = "127.0.0.1"
		}
		targetProto := strings.TrimSpace(r.Header.Get("x-gt-target-proto"))
		if targetProto == "" {
			targetProto = "http"
		}

		queryString := ""
		if r.URL.RawQuery != "" {
			q := r.URL.Query()
			if qHost := strings.TrimSpace(q.Get("_gt_host")); qHost != "" {
				targetHost = qHost
			}
			if qProto := strings.TrimSpace(q.Get("_gt_proto")); qProto != "" {
				targetProto = qProto
			}
			q.Del("admin_key")
			q.Del("key")
			q.Del("x-admin-key")
			q.Del("ticket")
			q.Del("_gt_host")
			q.Del("_gt_proto")
			if encoded := q.Encode(); encoded != "" {
				queryString = "?" + encoded
			}
		}

		if targetProto != "http" && targetProto != "https" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Target protocol must be http or https"})
			return
		}

		formattedHost, err := validateProxyTargetHost(targetHost)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			return
		}

		timeoutMs := 0
		if rawTO := r.Header.Get("x-gt-timeout"); rawTO != "" {
			if n, err := strconv.Atoi(rawTO); err == nil && n > 0 {
				timeoutMs = n
			}
		}
		insHeader := r.Header.Get("x-gt-insecure")
		insecure := insHeader == "1" || insHeader == "true"

		targetURL := fmt.Sprintf("%s://%s:%d%s%s", targetProto, formattedHost, port, subpath, queryString)
		s.proxyBridge.HandleHTTPProxyRequest(w, r, terminal.HTTPProxyOpts{
			HostID:    hostID,
			TargetURL: targetURL,
			TimeoutMs: timeoutMs,
			Insecure:  insecure,
		})
	}

	handleGenericRequest := func(w http.ResponseWriter, r *http.Request) {
		hostID := r.PathValue("hostId")
		rawURL := r.Header.Get("x-gt-target-url")
		if rawURL == "" {
			rawURL = r.URL.Query().Get("url")
		}
		if rawURL == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"success": false,
				"error":   "Target URL is required (via x-gt-target-url header or url query parameter)",
			})
			return
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Host == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid target URL format"})
			return
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Target URL must use http: or https: protocol"})
			return
		}

		timeoutMs := 0
		if rawTO := r.Header.Get("x-gt-timeout"); rawTO != "" {
			if n, err := strconv.Atoi(rawTO); err == nil && n > 0 {
				timeoutMs = n
			}
		}
		insHeader := r.Header.Get("x-gt-insecure")
		insecure := insHeader == "1" || insHeader == "true"

		s.proxyBridge.HandleHTTPProxyRequest(w, r, terminal.HTTPProxyOpts{
			HostID:    hostID,
			TargetURL: rawURL,
			TimeoutMs: timeoutMs,
			Insecure:  insecure,
		})
	}

	for _, prefix := range []string{"/api/proxy", "/api/admin/proxy"} {
		mux.Handle("GET "+prefix+"/{hostId}/ports", wrap(handlePorts))
		mux.Handle("GET "+prefix+"/{hostId}/egress", wrap(handleEgress))
		mux.Handle("GET "+prefix+"/{hostId}/speedtest/ping", wrap(handleSpeedtestPing))
		mux.Handle("GET "+prefix+"/{hostId}/speedtest/download", wrap(handleSpeedtestDownload))
		mux.Handle("POST "+prefix+"/{hostId}/speedtest/upload", wrap(handleSpeedtestUpload))
		mux.Handle("POST "+prefix+"/{hostId}/speedtest/probe", wrap(handleSpeedtestProbe))
		mux.Handle(prefix+"/{hostId}/port/{port}", wrap(handlePortProxy))
		mux.Handle(prefix+"/{hostId}/port/{port}/{rest...}", wrap(handlePortProxy))
		mux.Handle(prefix+"/{hostId}/request", wrap(handleGenericRequest))
	}
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
