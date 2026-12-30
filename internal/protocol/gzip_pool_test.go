package protocol

import (
	"bytes"
	"compress/gzip"
	"io"
	"sync"
	"testing"
)

func TestGzipPoolRoundTripAndConcatenatedMembers(t *testing.T) {
	part1 := bytes.Repeat([]byte("compressible-member-one-0123456789\n"), 200)
	part2 := make([]byte, 70*1024)
	for i := range part2 {
		part2[i] = byte((i*31 + 17) & 0xff)
	}

	gz1, err := GzipCompressBestSpeed(part1)
	if err != nil {
		t.Fatalf("GzipCompressBestSpeed: %v", err)
	}
	got1, err := GzipDecompress(gz1, 0)
	if err != nil {
		t.Fatalf("GzipDecompress(gz1): %v", err)
	}
	if !bytes.Equal(got1, part1) {
		t.Fatalf("part1 mismatch: got %d bytes, want %d", len(got1), len(part1))
	}

	gz2, err := GzipWrapNoCompression(part2)
	if err != nil {
		t.Fatalf("GzipWrapNoCompression: %v", err)
	}
	got2, err := GzipDecompress(gz2, 0)
	if err != nil {
		t.Fatalf("GzipDecompress(gz2): %v", err)
	}
	if !bytes.Equal(got2, part2) {
		t.Fatalf("part2 mismatch: got %d bytes, want %d", len(got2), len(part2))
	}

	// Verify concatenated RFC 1952 multi-member decoding with stdlib gzip.NewReader.
	combined := append(append([]byte(nil), gz1...), gz2...)
	gr, err := gzip.NewReader(bytes.NewReader(combined))
	if err != nil {
		t.Fatalf("gzip.NewReader(combined): %v", err)
	}
	gotAll, err := io.ReadAll(gr)
	if err != nil {
		_ = gr.Close()
		t.Fatalf("ReadAll(combined): %v", err)
	}
	if err := gr.Close(); err != nil {
		t.Fatalf("Close(combined): %v", err)
	}
	wantAll := append(append([]byte(nil), part1...), part2...)
	if !bytes.Equal(gotAll, wantAll) {
		t.Fatalf("combined mismatch: got %d bytes, want %d", len(gotAll), len(wantAll))
	}

	// Empty inputs
	if out, err := GzipCompressBestSpeed(nil); err != nil || out != nil {
		t.Fatalf("empty compress = %v, %v", out, err)
	}
	if out, err := GzipWrapNoCompression(nil); err != nil || out != nil {
		t.Fatalf("empty wrap = %v, %v", out, err)
	}
	if out, err := GzipDecompress(nil, 10); err != nil || out != nil {
		t.Fatalf("empty decompress = %v, %v", out, err)
	}
}

func TestGzipPoolMaxOutAndCorruptInput(t *testing.T) {
	plain := bytes.Repeat([]byte("A"), 4096)
	gz, err := GzipCompressBestSpeed(plain)
	if err != nil {
		t.Fatalf("GzipCompressBestSpeed: %v", err)
	}
	if _, err := GzipDecompress(gz, 1024); err == nil {
		t.Fatal("expected maxOut error for oversized payload")
	}

	// Corrupt input must fail without poisoning pool for subsequent calls.
	if _, err := GzipDecompress([]byte("not-a-gzip-stream"), 0); err == nil {
		t.Fatal("expected error for corrupt gzip input")
	}
	if _, err := GzipDecompress(gz[:len(gz)/2], 0); err == nil {
		t.Fatal("expected error for truncated gzip input")
	}

	got, err := GzipDecompress(gz, int64(len(plain)))
	if err != nil {
		t.Fatalf("expected pool to stay healthy after errors: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("decompressed payload mismatch after corrupt inputs")
	}
}

func TestGzipPoolConcurrentRace(t *testing.T) {
	plain := bytes.Repeat([]byte("concurrent-gzip-pool-test-"), 1024)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 16; i++ {
				var gz []byte
				var err error
				if (id+i)%2 == 0 {
					gz, err = GzipCompressBestSpeed(plain)
				} else {
					gz, err = GzipWrapNoCompression(plain)
				}
				if err != nil {
					t.Errorf("compress failed: %v", err)
					return
				}
				got, err := GzipDecompress(gz, int64(len(plain)))
				if err != nil {
					t.Errorf("decompress failed: %v", err)
					return
				}
				if !bytes.Equal(got, plain) {
					t.Errorf("round-trip mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkGzipCompress512KB_Pooled(b *testing.B) {
	chunk := bytes.Repeat([]byte("gt-hub pooled gzip benchmark payload 0123456789abcdef\n"), 512*1024/54+1)[:512*1024]
	b.SetBytes(int64(len(chunk)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := GzipCompressBestSpeed(chunk)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) == 0 {
			b.Fatal("empty compressed output")
		}
	}
}

func BenchmarkGzipCompress512KB_Unpooled(b *testing.B) {
	chunk := bytes.Repeat([]byte("gt-hub pooled gzip benchmark payload 0123456789abcdef\n"), 512*1024/54+1)[:512*1024]
	b.SetBytes(int64(len(chunk)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var out bytes.Buffer
		zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := zw.Write(chunk); err != nil {
			b.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			b.Fatal(err)
		}
		if out.Len() == 0 {
			b.Fatal("empty compressed output")
		}
	}
}
