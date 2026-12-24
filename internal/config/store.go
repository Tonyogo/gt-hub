package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

const DefaultServerURL = "http://localhost:8000"

type ContextConfig struct {
	Server string `json:"server"`
	Key    string `json:"key"`
}

type EffectiveConfig struct {
	Server  string `json:"server"`
	Key     string `json:"key"`
	Context string `json:"context"`
}

type AgentNameResult struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

type Store struct {
	dir string
}

var agentNameInvalidCharsRe = regexp.MustCompile(`[^a-z0-9-_]`)

func sanitizeAgentName(raw string) string {
	s := strings.ToLower(raw)
	s = agentNameInvalidCharsRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}

func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

func DefaultStore() *Store {
	if custom := strings.TrimSpace(os.Getenv("GT_CONFIG_DIR")); custom != "" {
		return NewStore(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	return NewStore(filepath.Join(home, ".gt"))
}

func (s *Store) ConfigDir() string {
	return s.dir
}

func (s *Store) ConfigFile() string {
	return filepath.Join(s.dir, "config.json")
}

func generateMachineID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) Load() (map[string]any, error) {
	data := map[string]any{}
	raw, err := os.ReadFile(s.ConfigFile())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	} else {
		var parsed map[string]any
		if jsonErr := json.Unmarshal(raw, &parsed); jsonErr != nil {
			return nil, fmt.Errorf("failed to parse config file %s: %w", s.ConfigFile(), jsonErr)
		}
		if parsed != nil {
			data = parsed
		}
	}

	needsSave := false

	if mid, ok := data["machineId"].(string); !ok || mid == "" {
		data["machineId"] = generateMachineID()
		needsSave = true
	}

	contexts, ok := data["contexts"].(map[string]any)
	if !ok || contexts == nil {
		contexts = map[string]any{}
		data["contexts"] = contexts
		needsSave = true
	}

	if _, hasDefault := contexts["default"]; !hasDefault {
		srv := DefaultServerURL
		if sVal, ok := data["server"].(string); ok && sVal != "" {
			srv = sVal
		}
		key := ""
		if kVal, ok := data["key"].(string); ok && kVal != "" {
			key = kVal
		}
		contexts["default"] = map[string]any{
			"server": srv,
			"key":    key,
		}
		needsSave = true
	}

	curCtx, _ := data["currentContext"].(string)
	if curCtx == "" || contexts[curCtx] == nil {
		data["currentContext"] = "default"
		needsSave = true
	}

	if needsSave {
		if err := s.Save(data); err != nil {
			return nil, err
		}
	}

	return data, nil
}

func (s *Store) Save(data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".config.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			cleanup()
			return err
		}
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, s.ConfigFile()); err != nil {
		cleanup()
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(s.ConfigFile(), 0o600)
		_ = os.Chmod(s.dir, 0o700)
	}
	return nil
}

func parseContextMap(data map[string]any) map[string]ContextConfig {
	out := map[string]ContextConfig{}
	rawContexts, _ := data["contexts"].(map[string]any)
	for name, val := range rawContexts {
		m, ok := val.(map[string]any)
		if !ok {
			continue
		}
		srv, _ := m["server"].(string)
		key, _ := m["key"].(string)
		out[name] = ContextConfig{
			Server: srv,
			Key:    key,
		}
	}
	return out
}

func (s *Store) GetContexts() (map[string]ContextConfig, error) {
	data, err := s.Load()
	if err != nil {
		return nil, err
	}
	return parseContextMap(data), nil
}

func (s *Store) GetCurrentContext() (string, error) {
	data, err := s.Load()
	if err != nil {
		return "", err
	}
	cur, _ := data["currentContext"].(string)
	return cur, nil
}

func (s *Store) UseContext(name string) error {
	data, err := s.Load()
	if err != nil {
		return err
	}
	contexts, _ := data["contexts"].(map[string]any)
	entry, ok := contexts[name].(map[string]any)
	if !ok {
		return fmt.Errorf("context '%s' does not exist", name)
	}
	data["currentContext"] = name
	data["server"], _ = entry["server"].(string)
	data["key"], _ = entry["key"].(string)
	return s.Save(data)
}

func (s *Store) SetContext(name string, server, key *string) error {
	data, err := s.Load()
	if err != nil {
		return err
	}
	contexts, _ := data["contexts"].(map[string]any)
	if contexts == nil {
		contexts = map[string]any{}
		data["contexts"] = contexts
	}
	existingSrv := DefaultServerURL
	existingKey := ""
	if entry, ok := contexts[name].(map[string]any); ok {
		if es, ok := entry["server"].(string); ok {
			existingSrv = es
		}
		if ek, ok := entry["key"].(string); ok {
			existingKey = ek
		}
	}
	newSrv := existingSrv
	if server != nil {
		newSrv = *server
	}
	newKey := existingKey
	if key != nil {
		newKey = *key
	}
	contexts[name] = map[string]any{
		"server": newSrv,
		"key":    newKey,
	}
	cur, _ := data["currentContext"].(string)
	if cur == "" {
		data["currentContext"] = name
		cur = name
	}
	if cur == name {
		if server != nil {
			data["server"] = *server
		}
		if key != nil {
			data["key"] = *key
		}
	}
	return s.Save(data)
}

func (s *Store) DeleteContext(name string) (bool, error) {
	data, err := s.Load()
	if err != nil {
		return false, err
	}
	contexts, _ := data["contexts"].(map[string]any)
	if name == "default" {
		contexts["default"] = map[string]any{
			"server": DefaultServerURL,
			"key":    "",
		}
		data["currentContext"] = "default"
		data["server"] = DefaultServerURL
		data["key"] = ""
		if err := s.Save(data); err != nil {
			return false, err
		}
		return true, nil
	}

	if _, exists := contexts[name]; !exists {
		return false, fmt.Errorf("context '%s' does not exist", name)
	}
	delete(contexts, name)
	if cur, _ := data["currentContext"].(string); cur == name {
		data["currentContext"] = "default"
		if def, ok := contexts["default"].(map[string]any); ok {
			data["server"], _ = def["server"].(string)
			data["key"], _ = def["key"].(string)
		}
	}
	if err := s.Save(data); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Store) GetMachineID() (string, error) {
	data, err := s.Load()
	if err != nil {
		return "", err
	}
	mid, _ := data["machineId"].(string)
	return mid, nil
}

func (s *Store) GetAgentName() (string, error) {
	data, err := s.Load()
	if err != nil {
		return "", err
	}
	name, _ := data["agentName"].(string)
	return name, nil
}

func (s *Store) SetAgentName(name string) error {
	sanitized := sanitizeAgentName(name)
	if sanitized == "" {
		return errors.New("invalid agent name: must contain alphanumeric characters, dashes, or underscores")
	}
	data, err := s.Load()
	if err != nil {
		return err
	}
	data["agentName"] = sanitized
	return s.Save(data)
}

func (s *Store) ResolveAgentName(env map[string]string) AgentNameResult {
	if env != nil {
		if raw := strings.TrimSpace(env["GT_AGENT_NAME"]); raw != "" {
			if sanitized := sanitizeAgentName(raw); sanitized != "" {
				return AgentNameResult{Name: sanitized, Source: "environment"}
			}
		}
	}
	if configured, err := s.GetAgentName(); err == nil && configured != "" {
		return AgentNameResult{Name: configured, Source: "configured"}
	}
	host, _ := os.Hostname()
	sanitizedHost := sanitizeAgentName(host)
	if sanitizedHost == "" {
		sanitizedHost = "host"
	}
	return AgentNameResult{Name: sanitizedHost, Source: "default"}
}

func (s *Store) GetEffectiveConfig(cliServer, cliKey, cliContext string, env map[string]string) (EffectiveConfig, error) {
	data, err := s.Load()
	if err != nil {
		return EffectiveConfig{}, err
	}
	curCtx, _ := data["currentContext"].(string)
	targetCtx := cliContext
	if targetCtx == "" {
		targetCtx = curCtx
	}
	if targetCtx == "" {
		targetCtx = "default"
	}

	contexts := parseContextMap(data)
	ctxCfg, ok := contexts[targetCtx]
	if !ok {
		if defCfg, hasDef := contexts["default"]; hasDef {
			ctxCfg = defCfg
		} else {
			ctxCfg = ContextConfig{Server: DefaultServerURL, Key: ""}
		}
	}

	dataServer, _ := data["server"].(string)
	dataKey, _ := data["key"].(string)

	var envServer, envAdminKey, envGTKey string
	if env != nil {
		envServer = env["GT_SERVER"]
		envAdminKey = env["ADMIN_SECRET_KEY"]
		envGTKey = env["GT_KEY"]
	}

	server := firstNonEmpty(cliServer, envServer, ctxCfg.Server, dataServer, DefaultServerURL)
	key := firstNonEmpty(cliKey, envAdminKey, envGTKey, ctxCfg.Key, dataKey)

	return EffectiveConfig{
		Server:  server,
		Key:     key,
		Context: targetCtx,
	}, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
