package client

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type CpSpec struct {
	IsRemote bool
	Host     string
	Path     string
}

var cpRetryBackoffFn = func(attempt int) time.Duration {
	// 500ms * 1.5^(attempt-1), capped at 3s
	d := 500.0
	for i := 1; i < attempt; i++ {
		d *= 1.5
		if d >= 3000.0 {
			return 3 * time.Second
		}
	}
	return time.Duration(d) * time.Millisecond
}

var contentRangeTotalRe = regexp.MustCompile(`/(\d+)`)

func ParseCpArgs(args []string) (src, dest CpSpec, err error) {
	if len(args) < 2 {
		return CpSpec{}, CpSpec{}, errors.New("Usage: gt cp <src> <dest>")
	}
	srcArg, destArg := args[0], args[1]
	srcRemote := IsRemoteSpec(srcArg)
	destRemote := IsRemoteSpec(destArg)

	if !srcRemote && !destRemote {
		return CpSpec{}, CpSpec{}, errors.New("Invalid arguments: at least one argument must be remote (<host>:<path>)")
	}
	if srcRemote && destRemote {
		return CpSpec{}, CpSpec{}, errors.New("Invalid arguments: cannot copy between two remote hosts directly")
	}

	if srcRemote {
		h, p := ParseRemoteSpec(srcArg)
		src = CpSpec{IsRemote: true, Host: h, Path: p}
	} else {
		src = CpSpec{IsRemote: false, Path: srcArg}
	}

	if destRemote {
		h, p := ParseRemoteSpec(destArg)
		dest = CpSpec{IsRemote: true, Host: h, Path: p}
	} else {
		dest = CpSpec{IsRemote: false, Path: destArg}
	}

	return src, dest, nil
}

func UploadLocalFile(ctx context.Context, c *ClientEnv, hostID, localPath, remotePath string) error {
	streams := c.streams()

	info, err := os.Stat(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("Local file not found: %s", localPath)
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("Directory upload is not supported in single-file cp: %s", localPath)
	}

	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	if remotePath == "" {
		remotePath = "."
	}

	rawFilename := filepath.Base(localPath)
	safeFilename := strings.NewReplacer(`"`, "_", "\r", "_", "\n", "_").Replace(rawFilename)

	rnd := make([]byte, 8)
	_, _ = rand.Read(rnd)
	boundary := "----GtFormBoundary" + hex.EncodeToString(rnd)

	head := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: application/octet-stream\r\n\r\n",
		boundary, safeFilename,
	)
	tail := fmt.Sprintf("\r\n--%s--\r\n", boundary)
	totalLen := int64(len(head)) + info.Size() + int64(len(tail))

	endpoint := fmt.Sprintf(
		"/api/terminal/files/upload?hostId=%s&path=%s",
		url.QueryEscape(hostID),
		url.QueryEscape(remotePath),
	)
	targetURL, err := ResolveEndpointURL(c.Server, endpoint, nil)
	if err != nil {
		return err
	}

	bodyReader := io.MultiReader(
		strings.NewReader(head),
		f,
		strings.NewReader(tail),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bodyReader)
	if err != nil {
		return err
	}
	req.ContentLength = totalLen
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	if c.Key != "" {
		req.Header.Set("x-admin-key", c.Key)
	}

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 0}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var parsed map[string]any
	_ = json.Unmarshal(rawResp, &parsed)

	if resp.StatusCode >= 400 || (parsed != nil && parsed["success"] == false) {
		errMsg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if parsed != nil {
			if m, ok := parsed["error"].(string); ok && m != "" {
				errMsg = m
			}
		}
		return fmt.Errorf("Upload failed: %s", errMsg)
	}

	fmt.Fprintf(streams.Out, "Successfully copied %s -> [%s]:%s (%.1f KB)\n", localPath, hostID, remotePath, float64(info.Size())/1024.0)
	return nil
}

func remoteBaseName(remotePath string) string {
	cleaned := strings.ReplaceAll(remotePath, "\\", "/")
	base := path.Base(cleaned)
	if base == "" || base == "." || base == "/" {
		return "download"
	}
	return base
}

func DownloadRemoteFile(ctx context.Context, c *ClientEnv, hostID, remotePath, localPath string) error {
	streams := c.streams()

	endpoint := fmt.Sprintf(
		"/api/terminal/files/download?hostId=%s&path=%s",
		url.QueryEscape(hostID),
		url.QueryEscape(remotePath),
	)
	targetURL, err := ResolveEndpointURL(c.Server, endpoint, nil)
	if err != nil {
		return err
	}

	destFile := localPath
	if st, err := os.Stat(localPath); err == nil && st.IsDir() {
		destFile = filepath.Join(localPath, remoteBaseName(remotePath))
	} else if strings.HasSuffix(localPath, "/") || strings.HasSuffix(localPath, "\\") {
		if mkErr := os.MkdirAll(localPath, 0o755); mkErr != nil {
			return mkErr
		}
		destFile = filepath.Join(localPath, remoteBaseName(remotePath))
	}

	parentDir := filepath.Dir(destFile)
	if mkErr := os.MkdirAll(parentDir, 0o755); mkErr != nil {
		return mkErr
	}

	partFile := destFile + ".part"
	const maxRetries = 10
	retryCount := 0
	allowResume := true

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 0}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var existingBytes int64
		if allowResume {
			if st, err := os.Stat(partFile); err == nil {
				existingBytes = st.Size()
			}
		}

		reqURL := targetURL
		if existingBytes == 0 {
			reqURL += "&compress=1"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return err
		}
		if c.Key != "" {
			req.Header.Set("x-admin-key", c.Key)
		}
		if existingBytes > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existingBytes))
			req.Header.Set("Accept-Encoding", "identity")
		} else {
			req.Header.Set("Accept-Encoding", "gzip")
		}

		resp, err := httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if retryCount >= maxRetries {
				return fmt.Errorf("Download failed after %d retries: %v", maxRetries, err)
			}
			retryCount++
			backoff := cpRetryBackoffFn(retryCount)
			fmt.Fprintf(streams.Err, "[gt cp] Transfer interrupted (%v). Resuming in %.1fs (retry %d/%d)...\n", err, backoff.Seconds(), retryCount, maxRetries)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			allowResume = true
			continue
		}

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			resp.Body.Close()
			_ = os.Remove(partFile)
			if allowResume {
				allowResume = false
				continue
			}
			return errors.New("Download failed: 416 Range Not Satisfiable")
		}

		if resp.StatusCode >= 400 {
			bodyBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			var parsed map[string]any
			_ = json.Unmarshal(bodyBytes, &parsed)
			errMsg := fmt.Sprintf("HTTP %d", resp.StatusCode)
			if parsed != nil {
				if m, ok := parsed["error"].(string); ok && m != "" {
					errMsg = m
				}
			}
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				if retryCount >= maxRetries {
					return fmt.Errorf("Download failed after %d retries: %s", maxRetries, errMsg)
				}
				retryCount++
				backoff := cpRetryBackoffFn(retryCount)
				fmt.Fprintf(streams.Err, "[gt cp] Transfer interrupted (%s). Resuming in %.1fs (retry %d/%d)...\n", errMsg, backoff.Seconds(), retryCount, maxRetries)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(backoff):
				}
				allowResume = true
				continue
			}
			return fmt.Errorf("Download failed: %s", errMsg)
		}

		isPartial := resp.StatusCode == http.StatusPartialContent
		openFlags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		currentExisting := int64(0)
		if isPartial {
			openFlags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
			currentExisting = existingBytes
		}

		isGzipBody := strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip")
		var expectedTotal int64 = -1
		if isPartial {
			if cr := resp.Header.Get("Content-Range"); cr != "" {
				if m := contentRangeTotalRe.FindStringSubmatch(cr); len(m) == 2 {
					if total, pErr := strconv.ParseInt(m[1], 10, 64); pErr == nil {
						expectedTotal = total
					}
				}
			}
		} else if isGzipBody {
			if rawUncomp := strings.TrimSpace(resp.Header.Get("X-Uncompressed-Length")); rawUncomp != "" {
				if total, pErr := strconv.ParseInt(rawUncomp, 10, 64); pErr == nil && total >= 0 {
					expectedTotal = total
				}
			}
		}
		if expectedTotal < 0 && !isGzipBody && resp.ContentLength >= 0 {
			expectedTotal = currentExisting + resp.ContentLength
		}

		outFile, openErr := os.OpenFile(partFile, openFlags, 0o644)
		if openErr != nil {
			resp.Body.Close()
			return fmt.Errorf("Failed to write local file: %v", openErr)
		}

		var bodyReader io.Reader = resp.Body
		var gzReader *gzip.Reader
		if isGzipBody {
			var gzErr error
			gzReader, gzErr = gzip.NewReader(resp.Body)
			if gzErr != nil {
				_ = outFile.Close()
				resp.Body.Close()
				return fmt.Errorf("Failed to decode gzip download stream: %v", gzErr)
			}
			bodyReader = gzReader
		}

		_, copyErr := io.Copy(outFile, bodyReader)
		if gzReader != nil {
			if gzCloseErr := gzReader.Close(); gzCloseErr != nil && copyErr == nil {
				copyErr = gzCloseErr
			}
		}
		closeOutErr := outFile.Close()
		resp.Body.Close()

		if copyErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if retryCount >= maxRetries {
				return fmt.Errorf("Download failed after %d retries: %v", maxRetries, copyErr)
			}
			retryCount++
			backoff := cpRetryBackoffFn(retryCount)
			fmt.Fprintf(streams.Err, "[gt cp] Transfer interrupted (%v). Resuming in %.1fs (retry %d/%d)...\n", copyErr, backoff.Seconds(), retryCount, maxRetries)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			allowResume = true
			continue
		}
		if closeOutErr != nil {
			return fmt.Errorf("Failed to write local file: %v", closeOutErr)
		}

		var currentSize int64
		if st, stErr := os.Stat(partFile); stErr == nil {
			currentSize = st.Size()
		}

		if expectedTotal >= 0 && currentSize != expectedTotal {
			if currentSize > expectedTotal {
				_ = os.Remove(partFile)
				allowResume = false
				continue
			}
			if retryCount >= maxRetries {
				return fmt.Errorf("Download failed after %d retries: Incomplete download: received %d/%d bytes", maxRetries, currentSize, expectedTotal)
			}
			retryCount++
			backoff := cpRetryBackoffFn(retryCount)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			allowResume = true
			continue
		}

		if err := os.Remove(destFile); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("Failed to finalize local file: %v", err)
		}
		if err := os.Rename(partFile, destFile); err != nil {
			return fmt.Errorf("Failed to finalize local file: %v", err)
		}

		resumedTag := ""
		if isPartial {
			resumedTag = " [resumed]"
		}
		fmt.Fprintf(streams.Out, "Successfully copied [%s]:%s -> %s (%.1f KB%s)\n", hostID, remotePath, destFile, float64(currentSize)/1024.0, resumedTag)
		return nil
	}
}

func RunCp(ctx context.Context, c *ClientEnv, args []string) error {
	if len(args) < 2 {
		return &ExitError{Code: 125, Msg: "Error: Missing arguments. Usage: gt cp <src> <dest>"}
	}
	src, dest, err := ParseCpArgs(args)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if src.IsRemote {
		hostID, _, err := ResolveHost(ctx, c, src.Host)
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
		}
		if err := DownloadRemoteFile(ctx, c, hostID, src.Path, dest.Path); err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
		}
		return nil
	}

	hostID, _, err := ResolveHost(ctx, c, dest.Host)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	if err := UploadLocalFile(ctx, c, hostID, src.Path, dest.Path); err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %v", err)}
	}
	return nil
}
