package terminal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultDownloadChunkSize  = 512 * 1024
	DefaultPrefetchWorkers    = 4
	MaxPrefetchWorkers        = 6
	DefaultUploadConcurrency  = 4
	DefaultFileRPCTimeout     = 30 * time.Second
	DefaultChunkFileTimeout   = 60 * time.Second
)

var fileCompressedExtensions = map[string]struct{}{
	"zip": {}, "gz": {}, "tgz": {}, "7z": {}, "rar": {}, "bz2": {}, "xz": {}, "zst": {},
	"png": {}, "jpg": {}, "jpeg": {}, "gif": {}, "webp": {}, "mp4": {}, "webm": {}, "mp3": {}, "woff2": {},
}

func isAlreadyCompressedFileName(name string) bool {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	_, ok := fileCompressedExtensions[ext]
	return ok
}

type RangeStreamResult struct {
	Reader        io.ReadCloser
	Unsatisfiable bool
	Ignored       bool
	LegacyNeeded  bool
	Start         int64
	End           int64
	Length        int64
	TotalSize     int64
}

type multiReadCloser struct {
	r       io.Reader
	closers []io.Closer
}

func (m *multiReadCloser) Read(p []byte) (int, error) {
	return m.r.Read(p)
}

func (m *multiReadCloser) Close() error {
	var firstErr error
	for _, c := range m.closers {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

var retryableRPCErrRe = regexp.MustCompile(`(?i)reconnected|previous RPC cancelled|not connected|offline`)

type FileService struct {
	hm *HostManager
}

func NewFileService(hm *HostManager) *FileService {
	return &FileService{hm: hm}
}

func decodeAgentChunkBytes(resData any, rawData []byte) ([]byte, error) {
	if len(rawData) > 0 {
		if m, ok := resData.(map[string]any); ok {
			if enc, _ := m["encoding"].(string); enc == "gzip" {
				return gunzipBytes(rawData)
			}
		}
		return rawData, nil
	}
	switch v := resData.(type) {
	case string:
		return base64.StdEncoding.DecodeString(v)
	case map[string]any:
		var buf []byte
		if rb, ok := v["rawBuffer"].([]byte); ok && len(rb) > 0 {
			buf = rb
		} else if b64, ok := v["data"].(string); ok && b64 != "" {
			var err error
			buf, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, err
			}
		}
		if enc, _ := v["encoding"].(string); enc == "gzip" {
			return gunzipBytes(buf)
		}
		return buf, nil
	default:
		return nil, nil
	}
}

func gunzipBytes(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(in))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	return io.ReadAll(gr)
}

func gzipBytesBestSpeed(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		zw = gzip.NewWriter(&out)
	}
	if _, err := zw.Write(in); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (fs *FileService) rpcWithRetry(ctx context.Context, hostID, action, targetPath string, params map[string]any, timeout time.Duration, maxRetries int) map[string]any {
	for attempt := 0; attempt <= maxRetries; attempt++ {
		res := fs.hm.SendFileRPC(ctx, hostID, action, targetPath, params, nil, timeout)
		if ok, _ := res["success"].(bool); ok {
			return res
		}
		errMsg, _ := res["error"].(string)
		if attempt < maxRetries && retryableRPCErrRe.MatchString(errMsg) {
			delay := time.Duration(400*(attempt+1)) * time.Millisecond
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return map[string]any{"success": false, "error": ctx.Err().Error()}
			}
			continue
		}
		return res
	}
	return map[string]any{"success": false, "error": "RPC failed"}
}

func (fs *FileService) ListFiles(ctx context.Context, hostID, targetPath string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{
			"success":     false,
			"currentPath": targetPath,
			"parentPath":  nil,
			"separator":   "/",
			"files":       []any{},
			"error":       "hostId is required",
		}
	}
	res := fs.rpcWithRetry(ctx, hostID, "list", targetPath, nil, DefaultFileRPCTimeout, 3)
	if ok, _ := res["success"].(bool); ok {
		if data, _ := res["data"].(map[string]any); data != nil {
			out := map[string]any{"success": true}
			for k, v := range data {
				out[k] = v
			}
			return out
		}
	}
	errMsg, _ := res["error"].(string)
	if errMsg == "" {
		errMsg = "Failed to list files from agent"
	}
	return map[string]any{
		"success":     false,
		"currentPath": targetPath,
		"parentPath":  nil,
		"separator":   "/",
		"files":       []any{},
		"error":       errMsg,
	}
}

func (fs *FileService) ReadFileContent(ctx context.Context, hostID, filePath string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "path": filePath, "size": 0, "isBinary": false, "error": "hostId is required"}
	}
	res := fs.rpcWithRetry(ctx, hostID, "read", filePath, map[string]any{"acceptEncoding": "gzip"}, DefaultFileRPCTimeout, 3)
	if ok, _ := res["success"].(bool); ok {
		if data, _ := res["data"].(map[string]any); data != nil {
			content, _ := data["content"].(string)
			if enc, _ := data["encoding"].(string); enc == "gzip" && content != "" {
				if raw, err := base64.StdEncoding.DecodeString(content); err == nil {
					if plain, gErr := gunzipBytes(raw); gErr == nil {
						content = string(plain)
					}
				}
			}
			out := map[string]any{"success": true}
			for k, v := range data {
				out[k] = v
			}
			out["content"] = content
			return out
		}
	}
	errMsg, _ := res["error"].(string)
	if errMsg == "" {
		errMsg = "Failed to read file from agent"
	}
	return map[string]any{"success": false, "path": filePath, "size": 0, "isBinary": false, "error": errMsg}
}

func (fs *FileService) SaveFileContent(ctx context.Context, hostID, filePath, content string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	return fs.hm.SendFileRPC(ctx, hostID, "write", filePath, map[string]any{"content": content}, nil, DefaultFileRPCTimeout)
}

func (fs *FileService) CreateDirectory(ctx context.Context, hostID, targetPath, dirName string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	return fs.hm.SendFileRPC(ctx, hostID, "mkdir", targetPath, map[string]any{"dirName": dirName}, nil, DefaultFileRPCTimeout)
}

func (fs *FileService) RenameFile(ctx context.Context, hostID, oldPath, newPath string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	return fs.hm.SendFileRPC(ctx, hostID, "rename", oldPath, map[string]any{"newPath": newPath}, nil, DefaultFileRPCTimeout)
}

func (fs *FileService) DeleteItem(ctx context.Context, hostID, targetPath string) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	return fs.hm.SendFileRPC(ctx, hostID, "delete", targetPath, nil, nil, DefaultFileRPCTimeout)
}

func (fs *FileService) StatFile(ctx context.Context, hostID, filePath string) (size int64, mtime int64, isDir bool, err error) {
	if strings.TrimSpace(hostID) == "" {
		return 0, 0, false, fmt.Errorf("hostId is required")
	}
	res := fs.rpcWithRetry(ctx, hostID, "stat", filePath, nil, DefaultFileRPCTimeout, 3)
	ok, _ := res["success"].(bool)
	data, _ := res["data"].(map[string]any)
	if !ok || data == nil {
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to stat file from agent"
		}
		return 0, 0, false, fmt.Errorf("%s", errMsg)
	}
	if v, ok := numVal(data["size"]); ok {
		size = int64(v)
	}
	if v, ok := numVal(data["mtime"]); ok {
		mtime = int64(v)
	}
	isDir, _ = data["isDirectory"].(bool)
	return size, mtime, isDir, nil
}

func (fs *FileService) DownloadChunk(ctx context.Context, hostID, filePath string, offset, length int64) ([]byte, int64, error) {
	params := map[string]any{
		"offset":         offset,
		"length":         length,
		"acceptEncoding": "gzip",
	}
	res := fs.rpcWithRetry(ctx, hostID, "download_chunk", filePath, params, DefaultChunkFileTimeout, 3)
	ok, _ := res["success"].(bool)
	if !ok {
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to read chunk from agent"
		}
		return nil, 0, fmt.Errorf("%s", errMsg)
	}
	data := res["data"]
	var totalSize int64
	if m, ok := data.(map[string]any); ok {
		if v, ok := numVal(m["size"]); ok {
			totalSize = int64(v)
		}
	}
	buf, err := decodeAgentChunkBytes(data, nil)
	if err != nil {
		return nil, 0, err
	}
	return buf, totalSize, nil
}

func (fs *FileService) OpenDownloadStream(ctx context.Context, hostID, filePath string, offset, length int64, hasRange bool, preferGzipPassthrough bool) (io.ReadCloser, int64, bool, error) {
	if strings.TrimSpace(hostID) == "" {
		return nil, 0, false, fmt.Errorf("hostId is required")
	}

	if hasRange && length > DefaultDownloadChunkSize {
		rc := fs.streamChunkedDownload(ctx, hostID, filePath, offset, length, preferGzipPassthrough)
		return rc, length, preferGzipPassthrough, nil
	}

	if !hasRange {
		peer := fs.hm.GetAgentPeer(hostID)
		supportsBinaryFile := peer != nil && peer.Caps().BinaryFile
		if supportsBinaryFile {
			res := fs.rpcWithRetry(ctx, hostID, "download_chunk", filePath, map[string]any{
				"acceptEncoding": "gzip",
				"maxInlineBytes": DefaultDownloadChunkSize,
			}, DefaultChunkFileTimeout, 3)
			if ok, _ := res["success"].(bool); !ok || res["data"] == nil {
				errMsg, _ := res["error"].(string)
				if errMsg == "" {
					errMsg = "Failed to fetch file from agent"
				}
				return nil, 0, false, fmt.Errorf("%s", errMsg)
			}
			if m, ok := res["data"].(map[string]any); ok {
				if tooLarge, _ := m["tooLargeForInline"].(bool); tooLarge {
					if totalSz, ok := numVal(m["size"]); ok {
						rc := fs.streamChunkedDownload(ctx, hostID, filePath, 0, int64(totalSz), preferGzipPassthrough)
						return rc, int64(totalSz), preferGzipPassthrough, nil
					}
				}
			}
			return fs.singleChunkReader(res["data"], preferGzipPassthrough)
		}

		if sz, _, _, err := fs.StatFile(ctx, hostID, filePath); err == nil && sz > DefaultDownloadChunkSize {
			rc := fs.streamChunkedDownload(ctx, hostID, filePath, 0, sz, preferGzipPassthrough)
			return rc, sz, preferGzipPassthrough, nil
		}
	}

	params := map[string]any{"acceptEncoding": "gzip"}
	if hasRange {
		params["offset"] = offset
		params["length"] = length
	}
	res := fs.rpcWithRetry(ctx, hostID, "download_chunk", filePath, params, DefaultChunkFileTimeout, 3)
	if ok, _ := res["success"].(bool); !ok || res["data"] == nil {
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to fetch file from agent"
		}
		return nil, 0, false, fmt.Errorf("%s", errMsg)
	}
	return fs.singleChunkReader(res["data"], preferGzipPassthrough)
}

func (fs *FileService) singleChunkReader(resData any, preferGzipPassthrough bool) (io.ReadCloser, int64, bool, error) {
	var rawSize int64 = -1
	if m, ok := resData.(map[string]any); ok {
		if v, ok := numVal(m["size"]); ok {
			rawSize = int64(v)
		}
	}
	if preferGzipPassthrough {
		if m, ok := resData.(map[string]any); ok {
			if enc, _ := m["encoding"].(string); enc == "gzip" {
				var gz []byte
				if rb, ok := m["rawBuffer"].([]byte); ok {
					gz = rb
				} else if b64, ok := m["data"].(string); ok {
					gz, _ = base64.StdEncoding.DecodeString(b64)
				}
				if rawSize < 0 {
					rawSize = int64(len(gz))
				}
				return io.NopCloser(bytes.NewReader(gz)), rawSize, true, nil
			}
		}
		plain, err := decodeAgentChunkBytes(resData, nil)
		if err != nil {
			return nil, 0, false, err
		}
		gz, err := gzipBytesBestSpeed(plain)
		if err != nil {
			return nil, 0, false, err
		}
		if rawSize < 0 {
			rawSize = int64(len(plain))
		}
		return io.NopCloser(bytes.NewReader(gz)), rawSize, true, nil
	}
	plain, err := decodeAgentChunkBytes(resData, nil)
	if err != nil {
		return nil, 0, false, err
	}
	if rawSize < 0 {
		rawSize = int64(len(plain))
	}
	return io.NopCloser(bytes.NewReader(plain)), rawSize, false, nil
}

func (fs *FileService) OpenRangeDownloadStream(ctx context.Context, hostID, filePath, rangeHeader string) (*RangeStreamResult, error) {
	if strings.TrimSpace(hostID) == "" {
		return nil, fmt.Errorf("hostId is required")
	}
	res := fs.rpcWithRetry(ctx, hostID, "download_chunk", filePath, map[string]any{
		"rangeHeader":    rangeHeader,
		"maxChunkBytes":  DefaultDownloadChunkSize,
		"maxInlineBytes": DefaultDownloadChunkSize,
		"acceptEncoding": "gzip",
	}, DefaultChunkFileTimeout, 3)
	if ok, _ := res["success"].(bool); !ok || res["data"] == nil {
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to fetch range from agent"
		}
		return nil, fmt.Errorf("%s", errMsg)
	}
	m, _ := res["data"].(map[string]any)
	if m == nil {
		return &RangeStreamResult{LegacyNeeded: true}, nil
	}
	if unsat, _ := m["rangeUnsatisfiable"].(bool); unsat {
		totalSz, _ := numVal(m["size"])
		return &RangeStreamResult{
			Unsatisfiable: true,
			TotalSize:     int64(totalSz),
		}, nil
	}
	startF, hasStart := numVal(m["rangeStart"])
	endF, hasEnd := numVal(m["rangeEnd"])
	lenF, hasLen := numVal(m["rangeLength"])
	sizeF, hasSize := numVal(m["size"])
	if !hasStart || !hasEnd || !hasLen || !hasSize {
		if ignored, _ := m["rangeIgnored"].(bool); ignored {
			return &RangeStreamResult{Ignored: true}, nil
		}
		return &RangeStreamResult{LegacyNeeded: true}, nil
	}

	rngStart := int64(startF)
	rngEnd := int64(endF)
	rngLength := int64(lenF)
	totalSize := int64(sizeF)

	firstChunk, err := decodeAgentChunkBytes(res["data"], nil)
	if err != nil {
		return nil, err
	}
	firstLen := int64(len(firstChunk))
	if firstLen >= rngLength {
		return &RangeStreamResult{
			Reader:    io.NopCloser(bytes.NewReader(firstChunk)),
			Start:     rngStart,
			End:       rngEnd,
			Length:    rngLength,
			TotalSize: totalSize,
		}, nil
	}

	tailStart := rngStart + firstLen
	tailLen := rngLength - firstLen
	tailRC := fs.streamChunkedDownload(ctx, hostID, filePath, tailStart, tailLen, false)
	combined := &multiReadCloser{
		r:       io.MultiReader(bytes.NewReader(firstChunk), tailRC),
		closers: []io.Closer{tailRC},
	}
	return &RangeStreamResult{
		Reader:    combined,
		Start:     rngStart,
		End:       rngEnd,
		Length:    rngLength,
		TotalSize: totalSize,
	}, nil
}

func (fs *FileService) streamChunkedDownload(ctx context.Context, hostID, filePath string, startOffset, totalLength int64, preferGzipPassthrough bool) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		if totalLength <= 0 {
			_ = pw.Close()
			return
		}

		numChunks := int((totalLength + DefaultDownloadChunkSize - 1) / DefaultDownloadChunkSize)
		workers := DefaultPrefetchWorkers
		if workers < 1 {
			workers = 1
		} else if workers > MaxPrefetchWorkers {
			workers = MaxPrefetchWorkers
		}
		if numChunks < workers {
			workers = numChunks
		}

		// Fast path for single-chunk streams (avoids worker goroutine setup)
		if numChunks == 1 {
			params := map[string]any{"offset": startOffset, "length": totalLength, "acceptEncoding": "gzip"}
			res := fs.rpcWithRetry(ctx, hostID, "download_chunk", filePath, params, DefaultChunkFileTimeout, 3)
			out, err := fs.extractStreamChunk(res, preferGzipPassthrough)
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if len(out) > 0 {
				if _, wErr := pw.Write(out); wErr != nil {
					return
				}
			}
			_ = pw.Close()
			return
		}

		type chunkResult struct {
			idx        int
			data       []byte
			compressed bool
			err        error
		}

		dlCtx, cancelDL := context.WithCancel(ctx)
		defer cancelDL()

		var gzipDisabled atomic.Bool
		jobCh := make(chan int, workers)
		doneCh := make(chan chunkResult, workers)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobCh {
					if dlCtx.Err() != nil {
						return
					}
					off := startOffset + int64(idx)*DefaultDownloadChunkSize
					length := int64(DefaultDownloadChunkSize)
					if off+length > startOffset+totalLength {
						length = startOffset + totalLength - off
					}
					params := map[string]any{"offset": off, "length": length}
					if !gzipDisabled.Load() {
						params["acceptEncoding"] = "gzip"
					}
					res := fs.rpcWithRetry(dlCtx, hostID, "download_chunk", filePath, params, DefaultChunkFileTimeout, 3)
					compressed := false
					if ok, _ := res["success"].(bool); ok {
						if m, ok := res["data"].(map[string]any); ok {
							if enc, _ := m["encoding"].(string); enc == "gzip" {
								compressed = true
							}
						}
					}
					if idx == 0 && length >= 4096 && !compressed {
						gzipDisabled.Store(true)
					}
					out, err := fs.extractStreamChunk(res, preferGzipPassthrough)
					select {
					case doneCh <- chunkResult{idx: idx, data: out, compressed: compressed, err: err}:
					case <-dlCtx.Done():
						return
					}
				}
			}()
		}

		nextDispatch := 0
		nextWrite := 0
		pending := make(map[int][]byte, workers)

		for nextDispatch < workers {
			jobCh <- nextDispatch
			nextDispatch++
		}

		for nextWrite < numChunks {
			var res chunkResult
			select {
			case res = <-doneCh:
			case <-dlCtx.Done():
				cancelDL()
				close(jobCh)
				_ = pw.CloseWithError(dlCtx.Err())
				wg.Wait()
				return
			}
			if res.err != nil {
				cancelDL()
				close(jobCh)
				_ = pw.CloseWithError(res.err)
				wg.Wait()
				return
			}
			pending[res.idx] = res.data

			for {
				out, ok := pending[nextWrite]
				if !ok {
					break
				}
				delete(pending, nextWrite)
				nextWrite++
				if nextDispatch < numChunks {
					jobCh <- nextDispatch
					nextDispatch++
				}
				if len(out) > 0 {
					if _, wErr := pw.Write(out); wErr != nil {
						cancelDL()
						close(jobCh)
						wg.Wait()
						return
					}
				}
			}
		}

		close(jobCh)
		wg.Wait()
		_ = pw.Close()
	}()
	return pr
}

func (fs *FileService) extractStreamChunk(res map[string]any, preferGzipPassthrough bool) ([]byte, error) {
	if ok, _ := res["success"].(bool); !ok || res["data"] == nil {
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to read chunk from agent"
		}
		return nil, fmt.Errorf("%s", errMsg)
	}
	if preferGzipPassthrough {
		if m, ok := res["data"].(map[string]any); ok && m["encoding"] == "gzip" {
			if rb, ok := m["rawBuffer"].([]byte); ok {
				return rb, nil
			}
			if b64, ok := m["data"].(string); ok {
				return base64.StdEncoding.DecodeString(b64)
			}
		}
		plain, err := decodeAgentChunkBytes(res["data"], nil)
		if err != nil {
			return nil, err
		}
		return gzipBytesBestSpeed(plain)
	}
	return decodeAgentChunkBytes(res["data"], nil)
}

func (fs *FileService) UploadChunk(ctx context.Context, hostID, targetDir, filename string, data []byte, offset int64, truncate, isLast bool) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	params := map[string]any{
		"filename": filename,
		"offset":   offset,
		"truncate": truncate,
		"isLast":   isLast,
	}
	wireData := data
	peer := fs.hm.GetAgentPeer(hostID)
	supportsBinary := peer != nil && peer.Caps().BinaryFile
	if supportsBinary && len(data) >= 4096 && !isAlreadyCompressedFileName(filename) {
		compressible := true
		if len(data) >= 65536 {
			if probe, err := gzipBytesBestSpeed(data[:16384]); err != nil || float64(len(probe)) >= 16384*0.98 {
				compressible = false
			}
		}
		if compressible {
			if gz, err := gzipBytesBestSpeed(data); err == nil && float64(len(gz)) < float64(len(data))*0.95 {
				params["encoding"] = "gzip"
				wireData = gz
			}
		}
	}
	if !supportsBinary {
		params["data"] = base64.StdEncoding.EncodeToString(wireData)
	}
	return fs.hm.SendFileRPC(ctx, hostID, "upload_chunk", targetDir, params, wireData, DefaultChunkFileTimeout)
}

func (fs *FileService) SaveUploadedStream(ctx context.Context, hostID, targetDir, filename string, r io.Reader) map[string]any {
	if strings.TrimSpace(hostID) == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	safeName := filepath.Base(strings.TrimSpace(filename))
	if safeName == "" || safeName == "." || safeName == ".." {
		safeName = fmt.Sprintf("upload-%d", time.Now().UnixMilli())
	}
	// Normalize Windows/POSIX base
	if idx := strings.LastIndexAny(safeName, `/\`); idx >= 0 {
		safeName = path.Base(strings.ReplaceAll(safeName, `\`, "/"))
	}

	const chunkSize = 512 * 1024
	buf := make([]byte, chunkSize)
	var currentOffset int64 = 0
	var wg sync.WaitGroup
	sem := make(chan struct{}, DefaultUploadConcurrency)
	var errMu sync.Mutex
	var uploadErr string

	setErr := func(msg string) {
		errMu.Lock()
		if uploadErr == "" {
			uploadErr = msg
		}
		errMu.Unlock()
	}
	hasErr := func() bool {
		errMu.Lock()
		e := uploadErr != ""
		errMu.Unlock()
		return e
	}

	for {
		if hasErr() {
			break
		}
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			setErr(err.Error())
			break
		}

		isEOF := err == io.EOF || err == io.ErrUnexpectedEOF
		if n == 0 && isEOF {
			if currentOffset == 0 {
				res := fs.UploadChunk(ctx, hostID, targetDir, safeName, nil, 0, true, true)
				if ok, _ := res["success"].(bool); !ok {
					errMsg, _ := res["error"].(string)
					if errMsg == "" {
						errMsg = "Failed to upload empty file to agent"
					}
					return map[string]any{"success": false, "error": errMsg}
				}
			}
			break
		}

		chunk := append([]byte(nil), buf[:n]...)
		off := currentOffset
		currentOffset += int64(n)

		if off == 0 {
			res := fs.UploadChunk(ctx, hostID, targetDir, safeName, chunk, 0, true, isEOF)
			if ok, _ := res["success"].(bool); !ok {
				errMsg, _ := res["error"].(string)
				if errMsg == "" {
					errMsg = "Failed to upload file chunk to agent"
				}
				return map[string]any{"success": false, "error": errMsg}
			}
			if isEOF {
				break
			}
			continue
		}

		sem <- struct{}{}
		wg.Add(1)
		go func(c []byte, offset int64, last bool) {
			defer wg.Done()
			defer func() { <-sem }()
			if hasErr() {
				return
			}
			res := fs.UploadChunk(ctx, hostID, targetDir, safeName, c, offset, false, last)
			if ok, _ := res["success"].(bool); !ok {
				errMsg, _ := res["error"].(string)
				if errMsg == "" {
					errMsg = "Failed to upload file chunk to agent"
				}
				setErr(errMsg)
			}
		}(chunk, off, isEOF)

		if isEOF {
			break
		}
	}

	wg.Wait()
	if uploadErr != "" {
		return map[string]any{"success": false, "error": uploadErr}
	}
	return map[string]any{"success": true}
}
