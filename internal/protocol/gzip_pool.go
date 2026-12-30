package protocol

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"sync"
)

type pooledGzipReader struct {
	br *bytes.Reader
	gr *gzip.Reader
}

var (
	gzipBestSpeedWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return zw
		},
	}
	gzipNoCompWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.NoCompression)
			return zw
		},
	}
	gzipReaderPool sync.Pool
)

// GzipCompressBestSpeed compresses in using a pooled gzip.BestSpeed writer.
func GzipCompressBestSpeed(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	return gzipWritePooled(&gzipBestSpeedWriterPool, in, len(in)/2+64)
}

// GzipWrapNoCompression wraps raw bytes in a valid RFC 1952 gzip member using
// deflate Stored Blocks (level 0, near-zero CPU) for concatenated gzip streams.
func GzipWrapNoCompression(in []byte) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	// Stored blocks add 5 bytes per 65535-byte deflate block plus 18-byte gzip header/trailer.
	return gzipWritePooled(&gzipNoCompWriterPool, in, len(in)+32+(len(in)/65535)*5)
}

func gzipWritePooled(pool *sync.Pool, in []byte, growCap int) ([]byte, error) {
	var out bytes.Buffer
	if len(in) >= 4096 && growCap > 0 {
		out.Grow(growCap)
	}
	zw := pool.Get().(*gzip.Writer)
	zw.Reset(&out)
	_, writeErr := zw.Write(in)
	closeErr := zw.Close()
	zw.Reset(io.Discard) // release reference to out's backing slice before pooling
	pool.Put(zw)
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out.Bytes(), nil
}

// GzipDecompress decompresses in using a pooled gzip.Reader. If maxOut > 0,
// enforces an upper bound of maxOut bytes to defend against zip-bomb payloads.
func GzipDecompress(in []byte, maxOut int64) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	var pgr *pooledGzipReader
	var err error
	if pooled := gzipReaderPool.Get(); pooled != nil {
		pgr = pooled.(*pooledGzipReader)
		pgr.br.Reset(in)
		err = pgr.gr.Reset(pgr.br)
		if err != nil {
			// Do not return a broken reader to the pool.
			pgr.br.Reset(nil)
			return nil, err
		}
	} else {
		br := bytes.NewReader(in)
		gr, newErr := gzip.NewReader(br)
		if newErr != nil {
			return nil, newErr
		}
		pgr = &pooledGzipReader{br: br, gr: gr}
	}

	var reader io.Reader = pgr.gr
	if maxOut > 0 {
		reader = io.LimitReader(pgr.gr, maxOut+1)
	}
	out, readErr := io.ReadAll(reader)
	closeErr := pgr.gr.Close()
	pgr.br.Reset(nil) // release reference to input slice before pooling or GC
	if readErr == nil && closeErr == nil {
		gzipReaderPool.Put(pgr)
	}
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if maxOut > 0 && int64(len(out)) > maxOut {
		return nil, fmt.Errorf("decompressed payload exceeds %d byte limit", maxOut)
	}
	return out, nil
}
