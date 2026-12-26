package config

import (
	"strconv"
	"strings"
	"time"
)

const (
	DefaultAdminSecretKey = "gt-hub"
	DefaultTimezone       = "Asia/Shanghai"
)

type HubConfig struct {
	Host                  string
	Port                  int
	AdminSecretKey        string
	LogLevel              string
	TimeZone              string
	EnableUI              bool
	ForwardProxyEnabled   bool
	ForwardProxyLanNoAuth bool
	LocalAgentEnabled     bool
}

func isValidTimezone(tz string) bool {
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" || strings.EqualFold(trimmed, "local") {
		return false
	}
	_, err := time.LoadLocation(trimmed)
	return err == nil
}

func resolveServerTimezone(getenv func(string) string) string {
	candidates := []string{
		getenv("TIME_ZONE"),
		getenv("TZ"),
		time.Local.String(),
	}
	for _, c := range candidates {
		trimmed := strings.TrimSpace(c)
		if isValidTimezone(trimmed) {
			return trimmed
		}
	}
	return DefaultTimezone
}

func resolveAdminSecretKey(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("ADMIN_SECRET_KEY")); v != "" {
		return v
	}
	if v := strings.TrimSpace(getenv("GT_KEY")); v != "" {
		return v
	}
	return DefaultAdminSecretKey
}

func LoadHubConfig(getenv func(string) string) HubConfig {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	host := getenv("GT_HOST")
	if host == "" {
		host = "0.0.0.0"
	}
	port := 8000
	if rawPort := strings.TrimSpace(getenv("PORT")); rawPort != "" {
		if p, err := strconv.Atoi(rawPort); err == nil && p > 0 {
			port = p
		}
	}
	logLevel := getenv("LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}
	return HubConfig{
		Host:                  host,
		Port:                  port,
		AdminSecretKey:        resolveAdminSecretKey(getenv),
		LogLevel:              logLevel,
		TimeZone:              resolveServerTimezone(getenv),
		EnableUI:              getenv("ENABLE_UI") != "false",
		ForwardProxyEnabled:   getenv("GT_FORWARD_PROXY_ENABLED") != "false",
		ForwardProxyLanNoAuth: getenv("GT_FORWARD_PROXY_LAN_NO_AUTH") != "false",
		LocalAgentEnabled:     getenv("GT_LOCAL_AGENT") != "false",
	}
}
