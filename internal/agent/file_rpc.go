package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
)

const (
	maxFileReadPreviewBytes = 5 * 1024 * 1024
	maxFileDirectReadBytes  = 10 * 1024 * 1024
	maxFileChunkBytes       = 16 * 1024 * 1024
	fileHandleCacheTTL      = 8 * time.Second
	fileHandleCacheMaxItems = 32
)

type fileHandleKey struct {
	path     string
	writable bool
}

type cachedFileHandle struct {
	key      fileHandleKey
	file     *os.File
	info     os.FileInfo
	refs     int
	retired  bool
	lastUsed time.Time
}

type fileHandleCache struct {
	mu       sync.Mutex
	entries  map[fileHandleKey]*cachedFileHandle
	pathGen  map[string]uint64
	ttl      time.Duration
	maxItems int
	sweeper  *time.Timer
}

var defaultFileHandleCache = newFileHandleCache(fileHandleCacheTTL, fileHandleCacheMaxItems)

func newFileHandleCache(ttl time.Duration, maxItems int) *fileHandleCache {
	if ttl <= 0 {
		ttl = fileHandleCacheTTL
	}
	if maxItems <= 0 {
		maxItems = fileHandleCacheMaxItems
	}
	return &fileHandleCache{
		entries:  make(map[fileHandleKey]*cachedFileHandle),
		pathGen:  make(map[string]uint64),
		ttl:      ttl,
		maxItems: maxItems,
	}
}

func (c *fileHandleCache) scheduleSweepLocked() {
	if len(c.entries) == 0 {
		if c.sweeper != nil {
			c.sweeper.Stop()
			c.sweeper = nil
		}
		return
	}
	if c.sweeper == nil {
		c.sweeper = time.AfterFunc(c.ttl, c.sweepExpired)
	}
}

func (c *fileHandleCache) sweepExpired() {
	now := time.Now()
	var toClose []*os.File
	c.mu.Lock()
	c.sweeper = nil
	for k, e := range c.entries {
		if now.Sub(e.lastUsed) >= c.ttl {
			delete(c.entries, k)
			e.retired = true
			if e.refs <= 0 && e.file != nil {
				toClose = append(toClose, e.file)
			}
		}
	}
	if len(c.entries) == 0 && len(c.pathGen) > 256 {
		c.pathGen = make(map[string]uint64)
	}
	c.scheduleSweepLocked()
	c.mu.Unlock()

	for _, f := range toClose {
		_ = f.Close()
	}
}

func (c *fileHandleCache) evictExcessLocked(toClose *[]*os.File) {
	for len(c.entries) > c.maxItems {
		var oldestKey fileHandleKey
		var oldest *cachedFileHandle
		for k, e := range c.entries {
			if e.refs > 0 {
				continue
			}
			if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
				oldestKey = k
				oldest = e
			}
		}
		if oldest == nil {
			// All entries currently referenced; mark oldest overall as retired so release closes it.
			for k, e := range c.entries {
				if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
					oldestKey = k
					oldest = e
				}
			}
		}
		if oldest == nil {
			return
		}
		delete(c.entries, oldestKey)
		oldest.retired = true
		if oldest.refs <= 0 && oldest.file != nil {
			*toClose = append(*toClose, oldest.file)
		}
	}
}

func (c *fileHandleCache) acquireRead(path string, diskInfo os.FileInfo) (*cachedFileHandle, error) {
	cleanPath := filepath.Clean(path)
	key := fileHandleKey{path: cleanPath, writable: false}
	now := time.Now()
	var toClose []*os.File

	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if !e.retired && now.Sub(e.lastUsed) < c.ttl && (diskInfo == nil || e.info == nil || os.SameFile(diskInfo, e.info)) {
			e.refs++
			e.lastUsed = now
			c.mu.Unlock()
			return e, nil
		}
		delete(c.entries, key)
		e.retired = true
		if e.refs <= 0 && e.file != nil {
			toClose = append(toClose, e.file)
		}
	}
	gen := c.pathGen[cleanPath]
	c.mu.Unlock()

	for _, f := range toClose {
		_ = f.Close()
	}

	f, err := os.Open(cleanPath)
	if err != nil {
		return nil, err
	}
	info, _ := f.Stat()

	var redundant *os.File
	var evictClose []*os.File
	c.mu.Lock()
	if existing, ok := c.entries[key]; ok && !existing.retired && (info == nil || existing.info == nil || os.SameFile(info, existing.info)) {
		existing.refs++
		existing.lastUsed = time.Now()
		c.mu.Unlock()
		_ = f.Close()
		return existing, nil
	}
	entry := &cachedFileHandle{
		key:      key,
		file:     f,
		info:     info,
		refs:     1,
		lastUsed: time.Now(),
	}
	if c.pathGen[cleanPath] != gen {
		entry.retired = true
	} else {
		if prev, ok := c.entries[key]; ok {
			delete(c.entries, key)
			prev.retired = true
			if prev.refs <= 0 && prev.file != nil {
				redundant = prev.file
			}
		}
		c.entries[key] = entry
		c.evictExcessLocked(&evictClose)
		c.scheduleSweepLocked()
	}
	c.mu.Unlock()

	if redundant != nil {
		_ = redundant.Close()
	}
	for _, cf := range evictClose {
		_ = cf.Close()
	}
	return entry, nil
}

func (c *fileHandleCache) acquireWrite(path string, truncate, retireAfter bool) (*cachedFileHandle, error) {
	cleanPath := filepath.Clean(path)
	if truncate {
		c.invalidate(cleanPath)
	} else {
		c.invalidateKey(fileHandleKey{path: cleanPath, writable: false})
	}

	key := fileHandleKey{path: cleanPath, writable: true}
	now := time.Now()
	var toClose []*os.File

	if !truncate {
		c.mu.Lock()
		if e, ok := c.entries[key]; ok {
			if !e.retired && now.Sub(e.lastUsed) < c.ttl {
				e.refs++
				e.lastUsed = now
				if retireAfter {
					delete(c.entries, key)
					e.retired = true
				}
				c.mu.Unlock()
				return e, nil
			}
			delete(c.entries, key)
			e.retired = true
			if e.refs <= 0 && e.file != nil {
				toClose = append(toClose, e.file)
			}
		}
		gen := c.pathGen[cleanPath]
		c.mu.Unlock()

		for _, f := range toClose {
			_ = f.Close()
		}

		f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, err
		}
		entry := &cachedFileHandle{
			key:      key,
			file:     f,
			refs:     1,
			lastUsed: time.Now(),
		}
		var evictClose []*os.File
		c.mu.Lock()
		if retireAfter || c.pathGen[cleanPath] != gen {
			entry.retired = true
		} else if existing, ok := c.entries[key]; ok && !existing.retired {
			existing.refs++
			existing.lastUsed = time.Now()
			c.mu.Unlock()
			_ = f.Close()
			return existing, nil
		} else {
			c.entries[key] = entry
			c.evictExcessLocked(&evictClose)
			c.scheduleSweepLocked()
		}
		c.mu.Unlock()
		for _, cf := range evictClose {
			_ = cf.Close()
		}
		return entry, nil
	}

	// truncate=true: open fresh with O_TRUNC and cache unless retireAfter is requested
	c.mu.Lock()
	gen := c.pathGen[cleanPath]
	c.mu.Unlock()

	f, err := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	entry := &cachedFileHandle{
		key:      key,
		file:     f,
		refs:     1,
		lastUsed: time.Now(),
	}
	var evictClose []*os.File
	c.mu.Lock()
	if retireAfter || c.pathGen[cleanPath] != gen {
		entry.retired = true
	} else {
		c.entries[key] = entry
		c.evictExcessLocked(&evictClose)
		c.scheduleSweepLocked()
	}
	c.mu.Unlock()
	for _, cf := range evictClose {
		_ = cf.Close()
	}
	return entry, nil
}

func (c *fileHandleCache) release(entry *cachedFileHandle) {
	if entry == nil {
		return
	}
	var closeFile *os.File
	c.mu.Lock()
	entry.refs--
	entry.lastUsed = time.Now()
	if entry.retired && entry.refs <= 0 && entry.file != nil {
		closeFile = entry.file
		entry.file = nil
	}
	c.mu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

func (c *fileHandleCache) invalidateKey(key fileHandleKey) {
	var closeFile *os.File
	c.mu.Lock()
	c.pathGen[key.path]++
	if e, ok := c.entries[key]; ok {
		delete(c.entries, key)
		e.retired = true
		if e.refs <= 0 && e.file != nil {
			closeFile = e.file
			e.file = nil
		}
	}
	c.scheduleSweepLocked()
	c.mu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

func (c *fileHandleCache) invalidate(path string) {
	cleanPath := filepath.Clean(path)
	var toClose []*os.File
	c.mu.Lock()
	c.pathGen[cleanPath]++
	for k, e := range c.entries {
		if k.path == cleanPath || security.IsSubpath(cleanPath, k.path) {
			delete(c.entries, k)
			c.pathGen[k.path]++
			e.retired = true
			if e.refs <= 0 && e.file != nil {
				toClose = append(toClose, e.file)
				e.file = nil
			}
		}
	}
	c.scheduleSweepLocked()
	c.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

func (c *fileHandleCache) CloseAll() {
	var toClose []*os.File
	c.mu.Lock()
	if c.sweeper != nil {
		c.sweeper.Stop()
		c.sweeper = nil
	}
	for k, e := range c.entries {
		delete(c.entries, k)
		c.pathGen[k.path]++
		e.retired = true
		if e.refs <= 0 && e.file != nil {
			toClose = append(toClose, e.file)
			e.file = nil
		}
	}
	c.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

func (c *fileHandleCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

var compressedExtensions = map[string]struct{}{
	"zip": {}, "gz": {}, "tgz": {}, "7z": {}, "rar": {}, "bz2": {}, "xz": {}, "zst": {},
	"png": {}, "jpg": {}, "jpeg": {}, "gif": {}, "webp": {}, "mp4": {}, "webm": {}, "mp3": {}, "woff2": {},
}

func isAlreadyCompressedExtension(p string) bool {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), ".")
	_, ok := compressedExtensions[ext]
	return ok
}

type FileRPCOptions struct {
	DefaultPermissionMode security.PermissionMode
	DefaultWorkspace      string
	TrustCallerPolicy     bool
	BinaryFile            bool
	SendControl           func(map[string]any, string)
	SendBinary            func([]byte)
	OnActivity            func()
}

func strVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func int64Val(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	raw, exists := m[key]
	if !exists || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func boolVal(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	raw, exists := m[key]
	if !exists || raw == nil {
		return false, false
	}
	b, ok := raw.(bool)
	return b, ok
}

func gzipDecompressLimited(in []byte, maxOut int64) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(in))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	out, err := io.ReadAll(io.LimitReader(gr, maxOut+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > maxOut {
		return nil, fmt.Errorf("decompressed payload exceeds %d byte limit", maxOut)
	}
	return out, nil
}

type parsedHTTPRange struct {
	start  int64
	end    int64
	length int64
}

func parseAgentRangeHeader(rangeHeader string, totalSize int64) (rng *parsedHTTPRange, unsatisfiable bool, ignored bool) {
	trimmed := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(trimmed, "bytes=") {
		return nil, false, true
	}
	if totalSize <= 0 {
		return nil, true, false
	}
	spec := strings.TrimSpace(trimmed[6:])
	if strings.Contains(spec, ",") {
		return nil, false, true
	}
	dash := strings.IndexByte(spec, '-')
	if dash == -1 {
		return nil, false, true
	}
	startStr := strings.TrimSpace(spec[:dash])
	endStr := strings.TrimSpace(spec[dash+1:])

	if startStr == "" {
		if endStr == "" {
			return nil, false, true
		}
		suffixLen, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffixLen <= 0 {
			return nil, false, true
		}
		start := totalSize - suffixLen
		if start < 0 {
			start = 0
		}
		end := totalSize - 1
		return &parsedHTTPRange{start: start, end: end, length: end - start + 1}, false, false
	}

	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || start < 0 {
		return nil, false, true
	}
	if start >= totalSize {
		return nil, true, false
	}
	if endStr == "" {
		end := totalSize - 1
		return &parsedHTTPRange{start: start, end: end, length: end - start + 1}, false, false
	}
	end, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil {
		return nil, false, true
	}
	if start > end {
		return nil, true, false
	}
	if end >= totalSize {
		end = totalSize - 1
	}
	return &parsedHTTPRange{start: start, end: end, length: end - start + 1}, false, false
}

func gzipCompressBestSpeed(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func tryCompressChunk(buf []byte, filePath, acceptEncoding string) []byte {
	if acceptEncoding != "gzip" || len(buf) < 4096 || isAlreadyCompressedExtension(filePath) {
		return nil
	}
	if len(buf) >= 65536 {
		probe, err := gzipCompressBestSpeed(buf[:16384])
		if err != nil || float64(len(probe)) >= 16384*0.98 {
			return nil
		}
	}
	gz, err := gzipCompressBestSpeed(buf)
	if err != nil {
		return nil
	}
	if float64(len(gz)) < float64(len(buf))*0.95 {
		return gz
	}
	return nil
}

func HandleFileRPC(control map[string]any, rawUpload []byte, opts FileRPCOptions) {
	reqID := strVal(control, "reqId")
	action := strVal(control, "action")
	targetPath := strVal(control, "path")
	params, _ := control["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}

	reply := func(success bool, data any, errMsg string) {
		if opts.OnActivity != nil {
			opts.OnActivity()
		}
		if opts.SendControl == nil {
			return
		}
		var errField any
		if errMsg != "" {
			errField = errMsg
		}
		opts.SendControl(map[string]any{
			"type":    "file_rpc_res",
			"reqId":   reqID,
			"success": success,
			"data":    data,
			"error":   errField,
		}, reqID)
	}

	replyBinaryChunk := func(meta map[string]any, rawData []byte) {
		if opts.OnActivity != nil {
			opts.OnActivity()
		}
		if opts.SendBinary == nil {
			return
		}
		payloadMeta := map[string]any{"success": true}
		for k, v := range meta {
			payloadMeta[k] = v
		}
		pkt, err := protocol.EncodeBinaryJSONBufferPacket(
			protocol.MsgFileChunkRes,
			protocol.ClampPacketID(reqID),
			payloadMeta,
			rawData,
		)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		opts.SendBinary(pkt)
	}

	mode := opts.DefaultPermissionMode
	if opts.TrustCallerPolicy && mode == "" {
		mode = security.PermissionMode(strVal(control, "permissionMode"))
	}
	if mode == "" {
		if envMode := strings.TrimSpace(os.Getenv("GT_PERMISSION_MODE")); envMode != "" {
			mode = security.PermissionMode(envMode)
		} else {
			mode = security.PermissionDefault
		}
	}
	workspace := opts.DefaultWorkspace
	if opts.TrustCallerPolicy && workspace == "" {
		workspace = strVal(control, "workspace")
	}
	if workspace == "" {
		workspace = os.Getenv("GT_AGENT_WORKSPACE")
	}

	resolvedPath := ResolveWorkingDir(targetPath)
	perm := security.CheckPathPermission(resolvedPath, mode, workspace)
	if !perm.Allowed {
		reply(false, nil, "SecurityException: "+perm.Reason)
		return
	}

	if action == "rename" {
		if newPath := strVal(params, "newPath"); newPath != "" {
			newResolved := ResolveWorkingDir(newPath)
			if np := security.CheckPathPermission(newResolved, mode, workspace); !np.Allowed {
				reply(false, nil, "SecurityException: "+np.Reason)
				return
			}
		}
	}

	if action == "mkdir" {
		dirName := strVal(params, "dirName")
		if dirName == "" {
			dirName = "new-folder"
		}
		if dirName == "." || dirName == ".." || strings.Contains(dirName, "..") || strings.ContainsAny(dirName, `/\`) {
			// Still run CheckPathPermission on joined path and reject traversal cleanly.
			joined := filepath.Join(resolvedPath, dirName)
			if dp := security.CheckPathPermission(joined, mode, workspace); !dp.Allowed {
				reply(false, nil, "SecurityException: "+dp.Reason)
				return
			}
			if dirName == "." || dirName == ".." || strings.Contains(dirName, "..") {
				reply(false, nil, "Invalid directory name")
				return
			}
		}
		newDir := filepath.Join(resolvedPath, dirName)
		if dp := security.CheckPathPermission(newDir, mode, workspace); !dp.Allowed {
			reply(false, nil, "SecurityException: "+dp.Reason)
			return
		}
	}

	if action == "upload_chunk" {
		rawName := strVal(params, "filename")
		sanitized := filepath.Base(rawName)
		if rawName == "" || sanitized == "" || sanitized == "." || sanitized == ".." {
			reply(false, nil, "Invalid filename")
			return
		}
		uploadFile := filepath.Join(resolvedPath, sanitized)
		if fp := security.CheckPathPermission(uploadFile, mode, workspace); !fp.Allowed {
			reply(false, nil, "SecurityException: "+fp.Reason)
			return
		}
	}

	switch action {
	case "list":
		st, err := os.Stat(resolvedPath)
		if err != nil {
			reply(false, nil, fmt.Sprintf("Path not found: %s", resolvedPath))
			return
		}
		if !st.IsDir() {
			reply(false, nil, "Target is not a directory")
			return
		}
		entries, err := os.ReadDir(resolvedPath)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		files := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			full := filepath.Join(resolvedPath, entry.Name())
			est, statErr := os.Stat(full)
			if statErr != nil {
				continue
			}
			isDir := est.IsDir()
			var size int64
			ext := ""
			if !isDir {
				size = est.Size()
				ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(entry.Name())), ".")
			}
			files = append(files, map[string]any{
				"name":        entry.Name(),
				"path":        full,
				"isDirectory": isDir,
				"size":        size,
				"updatedAt":   float64(est.ModTime().UnixMilli()),
				"extension":   ext,
			})
		}
		sort.Slice(files, func(i, j int) bool {
			di := files[i]["isDirectory"].(bool)
			dj := files[j]["isDirectory"].(bool)
			if di != dj {
				return di
			}
			ni := strings.ToLower(files[i]["name"].(string))
			nj := strings.ToLower(files[j]["name"].(string))
			if ni != nj {
				return ni < nj
			}
			return files[i]["name"].(string) < files[j]["name"].(string)
		})

		parent := filepath.Dir(resolvedPath)
		var parentAny any = parent
		if parent == resolvedPath {
			parentAny = nil
		}
		reply(true, map[string]any{
			"currentPath": resolvedPath,
			"parentPath":  parentAny,
			"separator":   string(filepath.Separator),
			"files":       files,
		}, "")

	case "read":
		st, err := os.Stat(resolvedPath)
		if err != nil {
			reply(false, nil, "File not found")
			return
		}
		if st.IsDir() {
			reply(false, nil, "Target is a directory")
			return
		}
		if st.Size() > maxFileReadPreviewBytes {
			reply(false, nil, "File exceeds 5MB preview limit")
			return
		}
		buf, err := os.ReadFile(resolvedPath)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		probeLen := len(buf)
		if probeLen > 1024 {
			probeLen = 1024
		}
		isBinary := bytes.IndexByte(buf[:probeLen], 0) >= 0 || !utf8.Valid(buf)

		if strVal(params, "acceptEncoding") == "gzip" && !isBinary && len(buf) >= 4096 {
			if gz, gzErr := gzipCompressBestSpeed(buf); gzErr == nil && len(gz) < len(buf) {
				reply(true, map[string]any{
					"path":     resolvedPath,
					"size":     st.Size(),
					"isBinary": false,
					"content":  base64.StdEncoding.EncodeToString(gz),
					"encoding": "gzip",
				}, "")
				return
			}
		}

		content := ""
		if !isBinary {
			content = string(buf)
		}
		reply(true, map[string]any{
			"path":     resolvedPath,
			"size":     st.Size(),
			"isBinary": isBinary,
			"content":  content,
		}, "")

	case "write":
		defaultFileHandleCache.invalidate(resolvedPath)
		if err := os.MkdirAll(filepath.Dir(resolvedPath), 0o755); err != nil {
			reply(false, nil, err.Error())
			return
		}
		content := strVal(params, "content")
		if err := os.WriteFile(resolvedPath, []byte(content), 0o644); err != nil {
			reply(false, nil, err.Error())
			return
		}
		reply(true, map[string]any{"success": true}, "")

	case "mkdir":
		dirName := strVal(params, "dirName")
		if dirName == "" {
			dirName = "new-folder"
		}
		full := filepath.Join(resolvedPath, dirName)
		if err := os.MkdirAll(full, 0o755); err != nil {
			reply(false, nil, err.Error())
			return
		}
		reply(true, map[string]any{"success": true}, "")

	case "rename":
		newRaw := strVal(params, "newPath")
		if newRaw == "" {
			reply(false, nil, "Missing newPath")
			return
		}
		newPath := ResolveWorkingDir(newRaw)
		defaultFileHandleCache.invalidate(resolvedPath)
		defaultFileHandleCache.invalidate(newPath)
		if err := os.Rename(resolvedPath, newPath); err != nil {
			reply(false, nil, err.Error())
			return
		}
		reply(true, map[string]any{"success": true}, "")

	case "delete":
		defaultFileHandleCache.invalidate(resolvedPath)
		st, err := os.Stat(resolvedPath)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		if st.IsDir() {
			err = os.RemoveAll(resolvedPath)
		} else {
			err = os.Remove(resolvedPath)
		}
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		reply(true, map[string]any{"success": true}, "")

	case "stat":
		st, err := os.Stat(resolvedPath)
		if err != nil {
			reply(false, nil, "File not found")
			return
		}
		reply(true, map[string]any{
			"size":        st.Size(),
			"mtime":       float64(st.ModTime().UnixMilli()),
			"isDirectory": st.IsDir(),
		}, "")

	case "upload_chunk":
		sanitized := filepath.Base(strVal(params, "filename"))
		full := filepath.Join(resolvedPath, sanitized)

		var data []byte
		if rawUpload != nil {
			data = rawUpload
		} else if b64 := strVal(params, "data"); b64 != "" {
			var decErr error
			data, decErr = base64.StdEncoding.DecodeString(b64)
			if decErr != nil {
				reply(false, nil, decErr.Error())
				return
			}
		}
		if strVal(params, "encoding") == "gzip" && len(data) > 0 {
			plain, gzErr := gzipDecompressLimited(data, maxFileChunkBytes)
			if gzErr != nil {
				reply(false, nil, gzErr.Error())
				return
			}
			data = plain
		}

		offset, hasOffset := int64Val(params, "offset")
		truncFlag, hasTrunc := boolVal(params, "truncate")
		truncate := (hasTrunc && truncFlag) || (hasOffset && offset == 0 && (!hasTrunc || truncFlag))
		isLast, _ := boolVal(params, "isLast")

		if !hasOffset {
			defaultFileHandleCache.invalidate(full)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				reply(false, nil, err.Error())
				return
			}
			if err := os.WriteFile(full, data, 0o644); err != nil {
				reply(false, nil, err.Error())
				return
			}
			reply(true, map[string]any{"success": true, "written": len(data)}, "")
			return
		}

		if offset < 0 {
			reply(false, nil, "Invalid offset")
			return
		}

		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			reply(false, nil, err.Error())
			return
		}
		handle, err := defaultFileHandleCache.acquireWrite(full, truncate, isLast)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		var writeErr error
		if len(data) > 0 {
			writeOff := offset
			if truncate {
				writeOff = 0
			}
			_, writeErr = handle.file.WriteAt(data, writeOff)
		}
		defaultFileHandleCache.release(handle)
		if writeErr != nil {
			defaultFileHandleCache.invalidate(full)
			reply(false, nil, writeErr.Error())
			return
		}
		reply(true, map[string]any{"success": true, "written": len(data), "offset": offset}, "")

	case "download_chunk":
		st, err := os.Stat(resolvedPath)
		if err != nil {
			reply(false, nil, "File not found")
			return
		}
		if st.IsDir() {
			reply(false, nil, "Target is a directory")
			return
		}

		useBinary := opts.BinaryFile
		if bf, ok := boolVal(control, "_binaryFile"); ok {
			useBinary = bf
		}
		if useBinary && opts.SendBinary == nil {
			useBinary = false
		}
		acceptEnc := strVal(params, "acceptEncoding")

		if rangeHeader := strVal(params, "rangeHeader"); rangeHeader != "" {
			rng, unsat, ignored := parseAgentRangeHeader(rangeHeader, st.Size())
			if unsat {
				reply(true, map[string]any{
					"size":               st.Size(),
					"rangeUnsatisfiable": true,
				}, "")
				return
			}
			if !ignored && rng != nil {
				maxChunk := int64(512 * 1024)
				if mc, ok := int64Val(params, "maxChunkBytes"); ok && mc > 0 {
					maxChunk = mc
				}
				if maxChunk > maxFileChunkBytes {
					maxChunk = maxFileChunkBytes
				}
				readLen := rng.length
				if readLen > maxChunk {
					readLen = maxChunk
				}
				handle, hErr := defaultFileHandleCache.acquireRead(resolvedPath, st)
				if hErr != nil {
					reply(false, nil, hErr.Error())
					return
				}
				buf := make([]byte, readLen)
				n, rErr := io.ReadFull(io.NewSectionReader(handle.file, rng.start, readLen), buf)
				defaultFileHandleCache.release(handle)
				if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
					reply(false, nil, rErr.Error())
					return
				}
				chunk := buf[:n]
				meta := map[string]any{
					"size":        st.Size(),
					"offset":      rng.start,
					"length":      n,
					"rangeStart":  rng.start,
					"rangeEnd":    rng.end,
					"rangeLength": rng.length,
				}
				if gz := tryCompressChunk(chunk, resolvedPath, acceptEnc); gz != nil {
					meta["encoding"] = "gzip"
					if useBinary {
						replyBinaryChunk(meta, gz)
						return
					}
					meta["data"] = base64.StdEncoding.EncodeToString(gz)
					reply(true, meta, "")
					return
				}
				if useBinary {
					replyBinaryChunk(meta, chunk)
					return
				}
				meta["data"] = base64.StdEncoding.EncodeToString(chunk)
				reply(true, meta, "")
				return
			}
		}

		offset, hasOffset := int64Val(params, "offset")
		length, hasLength := int64Val(params, "length")
		if !hasOffset && !hasLength {
			if maxInline, ok := int64Val(params, "maxInlineBytes"); ok && maxInline > 0 && st.Size() > maxInline {
				reply(true, map[string]any{
					"tooLargeForInline": true,
					"size":              st.Size(),
					"rangeIgnored":      strVal(params, "rangeHeader") != "",
				}, "")
				return
			}
			if st.Size() > maxFileDirectReadBytes {
				reply(false, nil, "File exceeds 10MB direct download limit; chunked range transfer required")
				return
			}
			buf, err := os.ReadFile(resolvedPath)
			if err != nil {
				reply(false, nil, err.Error())
				return
			}
			if gz := tryCompressChunk(buf, resolvedPath, acceptEnc); gz != nil {
				if useBinary {
					replyBinaryChunk(map[string]any{
						"encoding": "gzip",
						"size":     st.Size(),
						"offset":   0,
						"length":   len(buf),
					}, gz)
					return
				}
				reply(true, map[string]any{
					"data":     base64.StdEncoding.EncodeToString(gz),
					"encoding": "gzip",
					"size":     st.Size(),
					"offset":   0,
					"length":   len(buf),
				}, "")
				return
			}
			if useBinary {
				replyBinaryChunk(map[string]any{
					"size":   st.Size(),
					"offset": 0,
					"length": len(buf),
				}, buf)
				return
			}
			reply(true, base64.StdEncoding.EncodeToString(buf), "")
			return
		}

		if !hasOffset {
			offset = 0
		}
		if !hasLength {
			length = st.Size() - offset
		}
		if offset < 0 || length < 0 || offset > st.Size() {
			reply(false, nil, "Invalid offset or length")
			return
		}
		if length == 0 || offset == st.Size() {
			if useBinary {
				replyBinaryChunk(map[string]any{"size": st.Size(), "offset": offset, "length": 0}, nil)
				return
			}
			reply(true, map[string]any{"data": "", "size": st.Size(), "offset": offset, "length": 0}, "")
			return
		}

		safeLen := length
		if safeLen > st.Size()-offset {
			safeLen = st.Size() - offset
		}
		if safeLen > maxFileChunkBytes {
			safeLen = maxFileChunkBytes
		}
		handle, err := defaultFileHandleCache.acquireRead(resolvedPath, st)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}

		buf := make([]byte, safeLen)
		n, err := io.ReadFull(io.NewSectionReader(handle.file, offset, safeLen), buf)
		defaultFileHandleCache.release(handle)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			reply(false, nil, err.Error())
			return
		}
		chunk := buf[:n]

		if gz := tryCompressChunk(chunk, resolvedPath, acceptEnc); gz != nil {
			if useBinary {
				replyBinaryChunk(map[string]any{
					"encoding": "gzip",
					"size":     st.Size(),
					"offset":   offset,
					"length":   n,
				}, gz)
				return
			}
			reply(true, map[string]any{
				"data":     base64.StdEncoding.EncodeToString(gz),
				"encoding": "gzip",
				"size":     st.Size(),
				"offset":   offset,
				"length":   n,
			}, "")
			return
		}

		if useBinary {
			replyBinaryChunk(map[string]any{
				"size":   st.Size(),
				"offset": offset,
				"length": n,
			}, chunk)
			return
		}
		reply(true, map[string]any{
			"data":   base64.StdEncoding.EncodeToString(chunk),
			"size":   st.Size(),
			"offset": offset,
			"length": n,
		}, "")

	default:
		reply(false, nil, fmt.Sprintf("Unknown action: %s", action))
	}
}
