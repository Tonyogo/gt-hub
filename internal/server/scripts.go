package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const maxScriptSizeBytes = 1024 * 1024

var (
	scriptNameRe   = regexp.MustCompile(`^[a-zA-Z0-9_\-\.]+$`)
	scriptTitleRe  = regexp.MustCompile(`(?i)^#\s*@title:\s*(.+)$`)
	scriptDescRe   = regexp.MustCompile(`(?i)^#\s*@description:\s*(.+)$`)
	scriptInterpRe = regexp.MustCompile(`(?i)^#\s*@interpreter:\s*(.+)$`)
)

type ScriptMetadata struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Interpreter string `json:"interpreter"`
	Size        int64  `json:"size"`
	UpdatedAt   string `json:"updatedAt"`
}

type ScriptDetail struct {
	ScriptMetadata
	Content string `json:"content"`
}

type ScriptService struct {
	storageDir string
}

func NewScriptService(storageDir string) *ScriptService {
	dir := strings.TrimSpace(storageDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("GT_SCRIPTS_DIR"))
	}
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".gt", "scripts")
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	_ = os.MkdirAll(dir, 0o755)
	return &ScriptService{storageDir: dir}
}

func (s *ScriptService) validateName(name string) (string, error) {
	if name == "" || !scriptNameRe.MatchString(name) {
		return "", fmt.Errorf(`Invalid script name: "%s". Only letters, numbers, dots, dashes, and underscores are allowed.`, name)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return "", fmt.Errorf("Invalid script name: Path traversal detected.")
	}
	realRoot := s.storageDir
	if evalRoot, err := filepath.EvalSymlinks(s.storageDir); err == nil {
		realRoot = evalRoot
	}
	resolved := filepath.Join(realRoot, name)
	cleanRoot := filepath.Clean(realRoot) + string(filepath.Separator)
	if !strings.HasPrefix(resolved, cleanRoot) {
		return "", fmt.Errorf("Invalid script name: Path traversal detected.")
	}
	if info, err := os.Lstat(resolved); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("Invalid script name: Path traversal detected.")
		}
		if evalTarget, err := filepath.EvalSymlinks(resolved); err != nil || !strings.HasPrefix(evalTarget, cleanRoot) {
			return "", fmt.Errorf("Invalid script name: Path traversal detected.")
		}
	}
	return resolved, nil
}

func parseScriptMetadata(name, content string, info os.FileInfo) ScriptMetadata {
	lines := strings.Split(content, "\n")
	if len(lines) > 25 {
		lines = lines[:25]
	}

	var title, desc, interp string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if title == "" {
			if m := scriptTitleRe.FindStringSubmatch(trimmed); len(m) == 2 {
				title = strings.TrimSpace(m[1])
			}
		}
		if desc == "" {
			if m := scriptDescRe.FindStringSubmatch(trimmed); len(m) == 2 {
				desc = strings.TrimSpace(m[1])
			}
		}
		if interp == "" {
			if m := scriptInterpRe.FindStringSubmatch(trimmed); len(m) == 2 {
				interp = strings.TrimSpace(m[1])
			}
		}
	}

	if title == "" || title == "新脚本" {
		title = name
	}
	if desc == "描述信息" {
		desc = ""
	}
	if interp == "" {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".py":
			interp = "python3"
		case ".js":
			interp = "node"
		default:
			interp = "bash"
		}
	}

	return ScriptMetadata{
		Name:        name,
		Title:       title,
		Description: desc,
		Interpreter: interp,
		Size:        info.Size(),
		UpdatedAt:   info.ModTime().UTC().Format(time.RFC3339Nano),
	}
}

func (s *ScriptService) List() ([]ScriptMetadata, error) {
	if err := os.MkdirAll(s.storageDir, 0o755); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.storageDir)
	if err != nil {
		return nil, err
	}

	results := make([]ScriptMetadata, 0)
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		fullPath := filepath.Join(s.storageDir, entry.Name())
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(fullPath)
		if err != nil {
			continue
		}
		buf := make([]byte, 4096)
		n, _ := io.ReadFull(f, buf)
		if n == 0 && info.Size() > 0 {
			_, _ = f.Seek(0, 0)
			n, _ = f.Read(buf)
		}
		_ = f.Close()
		results = append(results, parseScriptMetadata(entry.Name(), string(buf[:n]), info))
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].UpdatedAt > results[j].UpdatedAt
	})
	return results, nil
}

func (s *ScriptService) Get(name string) (*ScriptDetail, error) {
	fullPath, err := s.validateName(name)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf(`Script "%s" not found`, name)
		}
		return nil, err
	}
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, err
	}
	meta := parseScriptMetadata(name, string(raw), info)
	return &ScriptDetail{
		ScriptMetadata: meta,
		Content:        string(raw),
	}, nil
}

func (s *ScriptService) Save(name, content string) (*ScriptMetadata, error) {
	fullPath, err := s.validateName(name)
	if err != nil {
		return nil, err
	}
	if len(content) > maxScriptSizeBytes {
		return nil, fmt.Errorf("Script size exceeds 1MB limit")
	}
	if err := os.MkdirAll(s.storageDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o755); err != nil {
		return nil, err
	}
	info, err := os.Stat(fullPath)
	if err != nil {
		return nil, err
	}
	meta := parseScriptMetadata(name, content, info)
	return &meta, nil
}

func (s *ScriptService) Delete(name string) error {
	fullPath, err := s.validateName(name)
	if err != nil {
		return err
	}
	if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func RegisterScriptRoutes(mux *http.ServeMux, svc *ScriptService, auth func(http.Handler) http.Handler) {
	wrap := func(h http.HandlerFunc) http.Handler {
		if auth != nil {
			return auth(h)
		}
		return h
	}

	listFn := func(w http.ResponseWriter, r *http.Request) {
		data, err := svc.List()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": data})
	}

	getFn := func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		data, err := svc.Get(name)
		if err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": data})
	}

	createFn := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name    *string `json:"name"`
			Content *string `json:"content"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxScriptSizeBytes+64*1024)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid request body"})
			return
		}
		if body.Name == nil || strings.TrimSpace(*body.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Script name is required"})
			return
		}
		if body.Content == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Script content must be a string"})
			return
		}
		data, err := svc.Save(strings.TrimSpace(*body.Name), *body.Content)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"success": true, "data": data})
	}

	updateFn := func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var body struct {
			Content *string `json:"content"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxScriptSizeBytes+64*1024)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid request body"})
			return
		}
		if body.Content == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Script content must be a string"})
			return
		}
		data, err := svc.Save(name, *body.Content)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": data})
	}

	deleteFn := func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := svc.Delete(name); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
	}

	for _, prefix := range []string{"/api/scripts", "/api/admin/scripts"} {
		mux.Handle("GET "+prefix, wrap(listFn))
		mux.Handle("GET "+prefix+"/", wrap(listFn))
		mux.Handle("GET "+prefix+"/{name}", wrap(getFn))
		mux.Handle("POST "+prefix, wrap(createFn))
		mux.Handle("POST "+prefix+"/", wrap(createFn))
		mux.Handle("PUT "+prefix+"/{name}", wrap(updateFn))
		mux.Handle("DELETE "+prefix+"/{name}", wrap(deleteFn))
	}
}
