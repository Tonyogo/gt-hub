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
	"unicode/utf8"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
)

const (
	maxFileReadPreviewBytes = 5 * 1024 * 1024
	maxFileDirectReadBytes  = 10 * 1024 * 1024
	maxFileChunkBytes       = 16 * 1024 * 1024
)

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
		if err := os.Rename(resolvedPath, newPath); err != nil {
			reply(false, nil, err.Error())
			return
		}
		reply(true, map[string]any{"success": true}, "")

	case "delete":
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

		offset, hasOffset := int64Val(params, "offset")
		truncFlag, hasTrunc := boolVal(params, "truncate")
		truncate := (hasTrunc && truncFlag) || (hasOffset && offset == 0 && (!hasTrunc || truncFlag))

		if !hasOffset {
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
		flags := os.O_CREATE | os.O_WRONLY
		if truncate {
			flags |= os.O_TRUNC
		}
		f, err := os.OpenFile(full, flags, 0o644)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		defer f.Close()

		if len(data) > 0 {
			writeOff := offset
			if truncate {
				writeOff = 0
			}
			if _, err := f.WriteAt(data, writeOff); err != nil {
				reply(false, nil, err.Error())
				return
			}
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

		offset, hasOffset := int64Val(params, "offset")
		length, hasLength := int64Val(params, "length")
		if !hasOffset && !hasLength {
			if maxInline, ok := int64Val(params, "maxInlineBytes"); ok && maxInline > 0 && st.Size() > maxInline {
				reply(true, map[string]any{
					"tooLargeForInline": true,
					"size":              st.Size(),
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
		f, err := os.Open(resolvedPath)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		defer f.Close()

		buf := make([]byte, safeLen)
		n, err := io.ReadFull(io.NewSectionReader(f, offset, safeLen), buf)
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
