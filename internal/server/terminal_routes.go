package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tonyogo/gt-hub/internal/mcp"
	"github.com/Tonyogo/gt-hub/internal/terminal"
	"github.com/Tonyogo/gt-hub/internal/version"
)

var (
	httpBadReqRe = regexp.MustCompile(`(?i)invalid|required|cannot be empty|not a directory|is a directory|already exists|malformed|multipart boundary not found|no files uploaded`)
	httpForbidRe = regexp.MustCompile(`(?i)permission denied|eacces|eperm|access denied|outside.*workspace|path traversal|sandbox|forbidden`)
	httpNotFndRe = regexp.MustCompile(`(?i)not found|no such file|no such task|enoent|does not exist`)
	httpUnavlRe  = regexp.MustCompile(`(?i)offline|unavailable|not connected|disconnected|reconnected.*cancelled`)
	httpTimeoRe  = regexp.MustCompile(`(?i)timed?\s*out`)
)

func mapRPCErrorToHTTPStatus(errMsg string, fallback int) int {
	if fallback <= 0 {
		fallback = http.StatusInternalServerError
	}
	msg := strings.TrimSpace(errMsg)
	if msg == "" {
		return fallback
	}
	if httpBadReqRe.MatchString(msg) {
		return http.StatusBadRequest
	}
	if httpForbidRe.MatchString(msg) {
		return http.StatusForbidden
	}
	if !strings.Contains(strings.ToLower(msg), "closing boundary") && httpNotFndRe.MatchString(msg) {
		return http.StatusNotFound
	}
	if httpUnavlRe.MatchString(msg) {
		return http.StatusServiceUnavailable
	}
	if httpTimeoRe.MatchString(msg) {
		return http.StatusGatewayTimeout
	}
	return fallback
}

type byteRange struct {
	start     int64
	end       int64
	length    int64
	totalSize int64
}

func parseRangeHeader(rangeHeader string, totalSize int64) (br *byteRange, unsatisfiable bool) {
	trimmed := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(trimmed, "bytes=") {
		return nil, false
	}
	if totalSize <= 0 {
		return nil, true
	}
	spec := strings.TrimSpace(trimmed[6:])
	if strings.Contains(spec, ",") {
		return nil, false
	}
	dash := strings.IndexByte(spec, '-')
	if dash == -1 {
		return nil, false
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])

	if startStr == "" {
		if endStr == "" {
			return nil, false
		}
		suffixLen, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffixLen <= 0 {
			return nil, false
		}
		start := totalSize - suffixLen
		if start < 0 {
			start = 0
		}
		end := totalSize - 1
		return &byteRange{start: start, end: end, length: end - start + 1, totalSize: totalSize}, false
	}

	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return nil, false
	}
	if start >= totalSize {
		return nil, true
	}
	if endStr == "" {
		end := totalSize - 1
		return &byteRange{start: start, end: end, length: end - start + 1, totalSize: totalSize}, false
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil {
		return nil, false
	}
	if start > end {
		return nil, true
	}
	if end >= totalSize {
		end = totalSize - 1
	}
	return &byteRange{start: start, end: end, length: end - start + 1, totalSize: totalSize}, false
}

var compressedExts = map[string]bool{
	".gz": true, ".tgz": true, ".zip": true, ".bz2": true, ".xz": true,
	".zst": true, ".7z": true, ".rar": true, ".br": true, ".lz4": true,
	".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".gif": true,
	".mp4": true, ".mkv": true, ".avi": true, ".mp3": true, ".flac": true,
	".woff": true, ".woff2": true, ".pdf": true,
}

var logSSEKeepaliveInterval = 25 * time.Second

func isCompressibleDownload(filename string) bool {
	return !compressedExts[strings.ToLower(filepath.Ext(filename))]
}

func sanitizeBasename(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	return path.Base(norm)
}

func RegisterTerminalRoutes(mux *http.ServeMux, s *Server) {
	wrap := func(h http.HandlerFunc) http.Handler {
		return s.auth.AdminAuthMiddleware(h)
	}

	extractHost := func(r *http.Request) string {
		if id := strings.TrimSpace(r.PathValue("hostId")); id != "" {
			return id
		}
		if id := strings.TrimSpace(r.PathValue("nodeId")); id != "" {
			return id
		}
		if id := strings.TrimSpace(r.URL.Query().Get("hostId")); id != "" {
			return id
		}
		if id := strings.TrimSpace(r.URL.Query().Get("nodeId")); id != "" {
			return id
		}
		return ""
	}

	handleGetHosts := func(w http.ResponseWriter, r *http.Request) {
		uptimeMs := time.Since(s.startTime).Milliseconds()
		writeJSON(w, http.StatusOK, map[string]any{
			"success":         true,
			"hosts":           s.hm.GetHosts(),
			"timezone":        s.cfg.TimeZone,
			"hubPort":         s.listenPort(),
			"serverStartTime": s.startTime.UnixMilli(),
			"serverUptimeMs":  uptimeMs,
		})
	}

	handlePruneHosts := func(w http.ResponseWriter, r *http.Request) {
		pruned := s.hm.PruneOfflineHosts(0)
		writeJSON(w, http.StatusOK, map[string]any{
			"success":     true,
			"prunedCount": len(pruned),
			"prunedIds":   pruned,
		})
	}

	handleGetVersion := func(w http.ResponseWriter, r *http.Request) {
		info := version.Get()
		writeJSON(w, http.StatusOK, map[string]any{
			"success":   true,
			"version":   info.Version,
			"gitCommit": info.GitCommit,
			"buildTime": info.BuildTime,
			"platform":  info.Platform,
			"timezone":  s.cfg.TimeZone,
		})
	}

	readJSONMap := func(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, error) {
		if r.Body == nil {
			return map[string]any{}, nil
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			return nil, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return map[string]any{}, nil
		}
		var m map[string]any
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, err
		}
		if m == nil {
			m = map[string]any{}
		}
		return m, nil
	}

	handleListFiles := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath := r.URL.Query().Get("path")
		res := s.fileSvc.ListFiles(r.Context(), hostID, targetPath)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleReadFile := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath := r.URL.Query().Get("path")
		if targetPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "path query parameter is required"})
			return
		}
		res := s.fileSvc.ReadFileContent(r.Context(), hostID, targetPath)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleSaveFile := func(w http.ResponseWriter, r *http.Request) {
		body, err := readJSONMap(w, r, 10*1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		hostID := extractHost(r)
		if hostID == "" {
			hostID, _ = body["hostId"].(string)
			hostID = strings.TrimSpace(hostID)
		}
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath, _ := body["path"].(string)
		if targetPath == "" {
			targetPath = r.URL.Query().Get("path")
		}
		if targetPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "path is required"})
			return
		}
		content, _ := body["content"].(string)
		if _, hasContent := body["content"]; !hasContent {
			content = r.URL.Query().Get("content")
		}
		res := s.fileSvc.SaveFileContent(r.Context(), hostID, targetPath, content)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleMkdir := func(w http.ResponseWriter, r *http.Request) {
		body, err := readJSONMap(w, r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		hostID := extractHost(r)
		if hostID == "" {
			hostID, _ = body["hostId"].(string)
			hostID = strings.TrimSpace(hostID)
		}
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath, _ := body["path"].(string)
		if targetPath == "" {
			targetPath = r.URL.Query().Get("path")
		}
		dirName, _ := body["dirName"].(string)
		if dirName == "" {
			dirName = r.URL.Query().Get("dirName")
		}
		if targetPath == "" || dirName == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "path and dirName are required"})
			return
		}
		res := s.fileSvc.CreateDirectory(r.Context(), hostID, targetPath, dirName)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleRename := func(w http.ResponseWriter, r *http.Request) {
		body, err := readJSONMap(w, r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		hostID := extractHost(r)
		if hostID == "" {
			hostID, _ = body["hostId"].(string)
			hostID = strings.TrimSpace(hostID)
		}
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		oldPath, _ := body["oldPath"].(string)
		if oldPath == "" {
			oldPath = r.URL.Query().Get("oldPath")
		}
		newPath, _ := body["newPath"].(string)
		if newPath == "" {
			newPath = r.URL.Query().Get("newPath")
		}
		if oldPath == "" || newPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "oldPath and newPath are required"})
			return
		}
		res := s.fileSvc.RenameFile(r.Context(), hostID, oldPath, newPath)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleDelete := func(w http.ResponseWriter, r *http.Request) {
		body, err := readJSONMap(w, r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		hostID := extractHost(r)
		if hostID == "" {
			hostID, _ = body["hostId"].(string)
			hostID = strings.TrimSpace(hostID)
		}
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath := r.URL.Query().Get("path")
		if targetPath == "" {
			targetPath, _ = body["path"].(string)
		}
		if targetPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "path query parameter is required"})
			return
		}
		res := s.fileSvc.DeleteItem(r.Context(), hostID, targetPath)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleDownload := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetPath := r.URL.Query().Get("path")
		if targetPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "path query parameter is required"})
			return
		}
		filename := sanitizeBasename(targetPath)
		if filename == "" || filename == "." || filename == "/" {
			filename = "download"
		}
		mimeType := mime.TypeByExtension(filepath.Ext(filename))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		rangeHeader := r.Header.Get("Range")
		if rangeHeader != "" {
			rangeRes, err := s.fileSvc.OpenRangeDownloadStream(r.Context(), hostID, targetPath, rangeHeader)
			if err != nil {
				writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusInternalServerError), map[string]any{
					"success": false,
					"error":   err.Error(),
				})
				return
			}
			if rangeRes.Unsatisfiable {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", rangeRes.TotalSize))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			if rangeRes.Reader != nil {
				defer rangeRes.Reader.Close()
				w.Header().Set("Content-Type", mimeType)
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rangeRes.Start, rangeRes.End, rangeRes.TotalSize))
				w.Header().Set("Content-Length", strconv.FormatInt(rangeRes.Length, 10))
				w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, url.PathEscape(filename)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.Copy(w, rangeRes.Reader)
				return
			}
			if rangeRes.LegacyNeeded {
				totalSize, _, _, err := s.fileSvc.StatFile(r.Context(), hostID, targetPath)
				if err != nil {
					writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusInternalServerError), map[string]any{
						"success": false,
						"error":   err.Error(),
					})
					return
				}
				rng, unsat := parseRangeHeader(rangeHeader, totalSize)
				if unsat {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				if rng != nil {
					rc, _, _, err := s.fileSvc.OpenDownloadStream(r.Context(), hostID, targetPath, rng.start, rng.length, true, false)
					if err != nil {
						writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusInternalServerError), map[string]any{
							"success": false,
							"error":   err.Error(),
						})
						return
					}
					defer rc.Close()

					w.Header().Set("Content-Type", mimeType)
					w.Header().Set("Accept-Ranges", "bytes")
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, rng.totalSize))
					w.Header().Set("Content-Length", strconv.FormatInt(rng.length, 10))
					w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, url.PathEscape(filename)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = io.Copy(w, rc)
					return
				}
			}
		}

		isInline := r.URL.Query().Get("inline") == "1" || r.URL.Query().Get("inline") == "true"
		acceptEnc := r.Header.Get("Accept-Encoding")
		reqCompress := r.URL.Query().Get("compress") == "1" || r.URL.Query().Get("compress") == "true" ||
			(r.Header.Get("cf-ray") != "" && !isInline)
		wantsCompress := strings.Contains(acceptEnc, "gzip") && reqCompress && isCompressibleDownload(filename)

		rc, totalSize, isGzipped, err := s.fileSvc.OpenDownloadStream(r.Context(), hostID, targetPath, 0, 0, false, wantsCompress)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusInternalServerError), map[string]any{
				"success": false,
				"error":   err.Error(),
			})
			return
		}
		defer rc.Close()

		disp := "attachment"
		if isInline {
			disp = "inline"
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", mimeType)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disp, url.PathEscape(filename)))

		if wantsCompress && isCompressibleDownload(filename) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Vary", "Accept-Encoding")
			if totalSize >= 0 {
				w.Header().Set("X-Uncompressed-Length", strconv.FormatInt(totalSize, 10))
			}
			w.WriteHeader(http.StatusOK)
			if isGzipped {
				_, _ = io.Copy(w, rc)
				return
			}
			gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			if _, copyErr := io.Copy(gz, rc); copyErr != nil {
				panic(http.ErrAbortHandler)
			}
			if closeErr := gz.Close(); closeErr != nil {
				panic(http.ErrAbortHandler)
			}
			return
		}

		if totalSize >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(totalSize, 10))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)
	}

	handleUpload := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		if hostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "hostId is required"})
			return
		}
		targetDir := r.URL.Query().Get("path")
		ct := r.Header.Get("Content-Type")
		if strings.Contains(strings.ToLower(ct), "multipart/form-data") {
			_, params, err := mime.ParseMediaType(ct)
			if err != nil || params["boundary"] == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Multipart boundary not found"})
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			uploaded := make([]string, 0)
			for {
				part, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{
						"success": false,
						"error":   "Unexpected end of multipart stream: " + err.Error(),
					})
					return
				}
				fn := part.FileName()
				if fn == "" {
					if part.FormName() == "path" && targetDir == "" {
						b, _ := io.ReadAll(io.LimitReader(part, 8192))
						targetDir = string(b)
					}
					_ = part.Close()
					continue
				}
				cleanName := sanitizeBasename(fn)
				saveRes := s.fileSvc.SaveUploadedStream(r.Context(), hostID, targetDir, cleanName, part)
				_ = part.Close()
				if ok, _ := saveRes["success"].(bool); !ok {
					errMsg, _ := saveRes["error"].(string)
					if errMsg == "" {
						errMsg = "Failed to save " + cleanName
					}
					writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), map[string]any{
						"success": false,
						"error":   errMsg,
					})
					return
				}
				uploaded = append(uploaded, cleanName)
			}
			if len(uploaded) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "No files uploaded"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"success": true, "uploaded": uploaded})
			return
		}

		rawFn := r.Header.Get("X-Filename")
		if decoded, err := url.PathUnescape(rawFn); err == nil && decoded != "" {
			rawFn = decoded
		}
		fn := sanitizeBasename(rawFn)
		if fn == "" || fn == "." || fn == ".." {
			fn = fmt.Sprintf("upload-%d", time.Now().UnixMilli())
		}
		res := s.fileSvc.SaveUploadedStream(r.Context(), hostID, targetDir, fn, r.Body)
		status := http.StatusOK
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			status = mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError)
		}
		writeJSON(w, status, res)
	}

	// Exec Handlers
	handleStartExec := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		body, err := readJSONMap(w, r, 10*1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		command, _ := body["command"].(string)
		scriptName, _ := body["scriptName"].(string)
		if strings.TrimSpace(command) == "" && strings.TrimSpace(scriptName) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": `Field "command" or "scriptName" is required`})
			return
		}
		var scriptArgs []string
		if rawArgs, exists := body["scriptArgs"]; exists && rawArgs != nil {
			arr, ok := rawArgs.([]any)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": `Field "scriptArgs" must be an array`})
				return
			}
			for _, a := range arr {
				scriptArgs = append(scriptArgs, fmt.Sprint(a))
			}
		}

		var waitMs int
		if rawW, exists := body["waitMs"]; exists && rawW != nil {
			wVal, ok := toFloat(rawW)
			if !ok || wVal < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": `Field "waitMs" must be a non-negative number`})
				return
			}
			waitMs = int(wVal)
		}

		var cbCfg *terminal.CallbackConfig
		if rawCB, exists := body["callback"]; exists && rawCB != nil {
			cbMap, ok := rawCB.(map[string]any)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Callback config must be an object"})
				return
			}
			validated, vErr := terminal.ValidateCallbackConfig(cbMap)
			if vErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": vErr.Error()})
				return
			}
			cbCfg = &validated
		}

		timeoutMs := 0
		if rawTO, exists := body["timeoutMs"]; exists && rawTO != nil {
			if tVal, ok := toFloat(rawTO); ok {
				timeoutMs = int(tVal)
			}
		}

		env := map[string]string{}
		if rawEnv, ok := body["env"].(map[string]any); ok {
			for k, v := range rawEnv {
				if v != nil {
					env[k] = fmt.Sprint(v)
				}
			}
		}
		cwd, _ := body["cwd"].(string)
		stdinVal, hasStdin := body["stdin"].(string)

		res := s.execSvc.StartExecution(r.Context(), hostID, terminal.StartExecutionOptions{
			Command:    command,
			ScriptName: scriptName,
			ScriptArgs: scriptArgs,
			Cwd:        cwd,
			TimeoutMs:  timeoutMs,
			WaitMs:     waitMs,
			Env:        env,
			Stdin:      stdinVal,
			HasStdin:   hasStdin,
			Callback:   cbCfg,
		})
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusBadRequest), res)
			return
		}
		status := http.StatusAccepted
		if comp, _ := res["completed"].(bool); comp {
			status = http.StatusOK
		}
		writeJSON(w, status, res)
	}

	handleGetExecStatus := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		taskID := r.PathValue("taskId")
		offset := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				offset = v
			}
		}
		res := s.execSvc.GetExecutionStatus(r.Context(), hostID, taskID, offset)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleKillExec := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		taskID := r.PathValue("taskId")
		body, _ := readJSONMap(w, r, 64*1024)
		sig, _ := body["signal"].(string)
		res := s.execSvc.KillExecution(r.Context(), hostID, taskID, sig)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	handleListExec := func(w http.ResponseWriter, r *http.Request) {
		hostID := extractHost(r)
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				limit = v
			}
		}
		res := s.execSvc.ListExecutions(r.Context(), hostID, limit)
		if ok, _ := res["success"].(bool); !ok {
			errMsg, _ := res["error"].(string)
			writeJSON(w, mapRPCErrorToHTTPStatus(errMsg, http.StatusInternalServerError), res)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	// Cron Handlers
	handleGetCronJobs := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		jobs, err := s.cronSvc.GetJobs(nodeID)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": jobs, "timezone": s.cfg.TimeZone})
	}

	handleAddCronJob := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		body, err := readJSONMap(w, r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		job, err := s.cronSvc.AddJob(nodeID, body)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"success": true, "data": job})
	}

	handleUpdateCronJob := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		jobID := r.PathValue("jobId")
		body, err := readJSONMap(w, r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "error": "Invalid JSON body"})
			return
		}
		job, err := s.cronSvc.UpdateJob(nodeID, jobID, body)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": job})
	}

	handleDeleteCronJob := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		jobID := r.PathValue("jobId")
		ok, err := s.cronSvc.DeleteJob(nodeID, jobID)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": fmt.Sprintf(`Job "%s" not found on node "%s"`, jobID, nodeID)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": fmt.Sprintf(`Job "%s" deleted successfully`, jobID)})
	}

	handleTriggerCronJob := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		jobID := r.PathValue("jobId")
		if err := s.cronSvc.TriggerJob(nodeID, jobID); err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": fmt.Sprintf(`Execution triggered for job "%s"`, jobID)})
	}

	handleCronJobLogs := func(w http.ResponseWriter, r *http.Request) {
		nodeID := extractHost(r)
		jobID := r.PathValue("jobId")
		offset := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				offset = v
			}
		}
		logs, err := s.cronSvc.GetJobLogs(nodeID, jobID, offset)
		if err != nil {
			writeJSON(w, mapRPCErrorToHTTPStatus(err.Error(), http.StatusBadRequest), map[string]any{"success": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, logs)
	}

	// Logs SSE / JSON
	handleLogs := func(w http.ResponseWriter, r *http.Request) {
		isStream := r.URL.Query().Get("stream") == "true" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
		if !isStream {
			writeJSON(w, http.StatusOK, map[string]any{
				"success": true,
				"logs":    s.logSvc.History(),
			})
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		histPayload, _ := json.Marshal(map[string]any{
			"type": "history",
			"logs": s.logSvc.History(),
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", histPayload)
		if flusher != nil {
			flusher.Flush()
		}

		ch, takeDropped, unsub := s.logSvc.SubscribeWithStats()
		defer unsub()

		ticker := time.NewTicker(logSSEKeepaliveInterval)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			case entry, ok := <-ch:
				if !ok {
					return
				}
				if dropped := takeDropped(); dropped > 0 {
					gapPayload, _ := json.Marshal(map[string]any{
						"type": "log",
						"log": map[string]any{
							"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
							"level":     "warn",
							"message":   fmt.Sprintf("[Logs] Dropped %d live log entries due to slow consumer", dropped),
						},
					})
					if _, err := fmt.Fprintf(w, "data: %s\n\n", gapPayload); err != nil {
						return
					}
				}
				payload, _ := json.Marshal(map[string]any{
					"type": "log",
					"log":  entry,
				})
				if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}

	// MCP Handlers
	handleMCPGet := func(w http.ResponseWriter, r *http.Request) {
		info := version.Get()
		writeJSON(w, http.StatusOK, map[string]any{
			"success":  true,
			"name":     "gt-mcp",
			"version":  info.Version,
			"protocol": "mcp-jsonrpc-2.0",
		})
	}

	handleMCPPost := func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 10*1024*1024))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "Parse error"},
			})
			return
		}
		var payload any
		if err := json.Unmarshal(raw, &payload); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "Parse error"},
			})
			return
		}

		rawRO := r.Header.Get("x-mcp-readonly")
		if rawRO == "" {
			rawRO = r.URL.Query().Get("readOnly")
		}
		readOnly := rawRO == "true" || rawRO == "1"

		var allowedNodes []string
		rawNodes := r.Header.Get("x-mcp-nodes")
		if rawNodes == "" {
			rawNodes = r.URL.Query().Get("nodes")
		}
		if strings.TrimSpace(rawNodes) != "" {
			for _, part := range strings.Split(rawNodes, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					allowedNodes = append(allowedNodes, trimmed)
				}
			}
		}

		maxOut := 0
		rawMaxOut := r.Header.Get("x-mcp-max-output")
		if rawMaxOut == "" {
			rawMaxOut = r.URL.Query().Get("maxOutput")
		}
		if rawMaxOut != "" {
			if n, err := strconv.Atoi(rawMaxOut); err == nil && n > 0 {
				maxOut = n
			}
		}

		engine := mcp.NewEngine(s.mcpAdapter, &mcp.SecurityPolicy{
			ReadOnly:       readOnly,
			AllowedNodes:   allowedNodes,
			MaxOutputChars: maxOut,
		})
		res := engine.HandleMessage(r.Context(), payload)
		if res == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}

	for _, prefix := range []string{"/api/terminal", "/api/admin/terminal"} {
		// Hosts
		mux.Handle("GET "+prefix+"/hosts", wrap(handleGetHosts))
		mux.Handle("DELETE "+prefix+"/hosts/offline", wrap(handlePruneHosts))

		// Files (query-based)
		mux.Handle("GET "+prefix+"/files/list", wrap(handleListFiles))
		mux.Handle("GET "+prefix+"/files/content", wrap(handleReadFile))
		mux.Handle("POST "+prefix+"/files/save", wrap(handleSaveFile))
		mux.Handle("POST "+prefix+"/files/mkdir", wrap(handleMkdir))
		mux.Handle("POST "+prefix+"/files/rename", wrap(handleRename))
		mux.Handle("DELETE "+prefix+"/files/delete", wrap(handleDelete))
		mux.Handle("GET "+prefix+"/files/download", wrap(handleDownload))
		mux.Handle("POST "+prefix+"/files/upload", wrap(handleUpload))

		// Files (RESTful hostId aliases)
		mux.Handle("GET "+prefix+"/files/{hostId}/list", wrap(handleListFiles))
		mux.Handle("GET "+prefix+"/files/{hostId}/content", wrap(handleReadFile))
		mux.Handle("POST "+prefix+"/files/{hostId}/save", wrap(handleSaveFile))
		mux.Handle("POST "+prefix+"/files/{hostId}/mkdir", wrap(handleMkdir))
		mux.Handle("POST "+prefix+"/files/{hostId}/rename", wrap(handleRename))
		mux.Handle("DELETE "+prefix+"/files/{hostId}/delete", wrap(handleDelete))
		mux.Handle("GET "+prefix+"/files/{hostId}/download", wrap(handleDownload))
		mux.Handle("POST "+prefix+"/files/{hostId}/upload", wrap(handleUpload))

		// Exec
		mux.Handle("POST "+prefix+"/exec/{hostId}", wrap(handleStartExec))
		mux.Handle("GET "+prefix+"/exec/{hostId}/{taskId}", wrap(handleGetExecStatus))
		mux.Handle("POST "+prefix+"/exec/{hostId}/{taskId}/kill", wrap(handleKillExec))
		mux.Handle("GET "+prefix+"/exec/{hostId}", wrap(handleListExec))

		// Cron
		mux.Handle("GET "+prefix+"/cron/{nodeId}", wrap(handleGetCronJobs))
		mux.Handle("POST "+prefix+"/cron/{nodeId}", wrap(handleAddCronJob))
		mux.Handle("PATCH "+prefix+"/cron/{nodeId}/{jobId}", wrap(handleUpdateCronJob))
		mux.Handle("DELETE "+prefix+"/cron/{nodeId}/{jobId}", wrap(handleDeleteCronJob))
		mux.Handle("POST "+prefix+"/cron/{nodeId}/{jobId}/run", wrap(handleTriggerCronJob))
		mux.Handle("GET "+prefix+"/cron/{nodeId}/{jobId}/logs", wrap(handleCronJobLogs))

		// Logs, Version, MCP
		mux.Handle("GET "+prefix+"/logs", wrap(handleLogs))
		mux.Handle("GET "+prefix+"/version", wrap(handleGetVersion))
		mux.Handle("GET "+prefix+"/mcp", wrap(handleMCPGet))
		mux.Handle("POST "+prefix+"/mcp", wrap(handleMCPPost))
	}
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// unused import guard
var _ = bufio.NewReader
