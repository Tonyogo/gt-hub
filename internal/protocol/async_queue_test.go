package protocol

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAsyncWriterOrderingCopyAndBounds(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	var got []AsyncFrame

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 10,
		WriteFn: func(f AsyncFrame) error {
			<-gate
			mu.Lock()
			got = append(got, f)
			mu.Unlock()
			return nil
		},
	})

	b1 := []byte("abc")
	if !w.Enqueue(AsyncFrame{Binary: true, Data: b1}) {
		t.Fatal("enqueue b1 failed")
	}
	b1[0] = 'Z' // mutate caller slice after enqueue

	if !w.Enqueue(AsyncFrame{Binary: false, Data: []byte("defg")}) {
		t.Fatal("enqueue b2 failed")
	}

	// Drain goroutine may have already popped b1 (blocked on gate) or not.
	// Enqueue enough to strictly exceed MaxBytes=10 regardless.
	if w.Enqueue(AsyncFrame{Binary: true, Data: []byte("12345678901")}) {
		t.Fatal("expected overflow enqueue to return false immediately")
	}

	close(gate)
	w.Close(true)
	if w.Enqueue(AsyncFrame{Binary: true, Data: []byte("x")}) {
		t.Fatal("expected enqueue after Close(true) to return false")
	}
	w.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("got %d frames, want 2", len(got))
	}
	if !got[0].Binary || !bytes.Equal(got[0].Data, []byte("abc")) {
		t.Fatalf("frame 0 = %+v, want binary 'abc'", got[0])
	}
	if got[1].Binary || !bytes.Equal(got[1].Data, []byte("defg")) {
		t.Fatalf("frame 1 = %+v, want text 'defg'", got[1])
	}
}

func TestAsyncWriterCloseAbortUnblocks(t *testing.T) {
	unblock := make(chan struct{})
	started := make(chan struct{})
	var aborted atomic.Bool
	var written atomic.Int32

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024,
		WriteFn: func(f AsyncFrame) error {
			if written.Add(1) == 1 {
				close(started)
				<-unblock
			}
			return nil
		},
		OnAbort: func() {
			if aborted.CompareAndSwap(false, true) {
				close(unblock)
			}
		},
	})

	w.Enqueue(AsyncFrame{Binary: true, Data: []byte("first")})
	<-started
	w.Enqueue(AsyncFrame{Binary: true, Data: []byte("dropped")})

	w.Close(false)
	done := make(chan struct{})
	go func() {
		w.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close(false) did not exit promptly")
	}
	if !aborted.Load() {
		t.Fatal("expected OnAbort to be invoked")
	}
	if written.Load() != 1 {
		t.Fatalf("expected dropped frame not written, got written=%d", written.Load())
	}
}

func TestAsyncWriterWriteErrorStopsQueue(t *testing.T) {
	boom := errors.New("boom")
	var errCount atomic.Int32
	var gotErr error
	var mu sync.Mutex

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024,
		WriteFn: func(f AsyncFrame) error {
			return boom
		},
		OnError: func(err error) {
			errCount.Add(1)
			mu.Lock()
			gotErr = err
			mu.Unlock()
		},
	})

	w.Enqueue(AsyncFrame{Binary: true, Data: []byte("a")})
	w.Enqueue(AsyncFrame{Binary: true, Data: []byte("b")})
	w.Wait()

	if errCount.Load() != 1 {
		t.Fatalf("expected OnError once, got %d", errCount.Load())
	}
	mu.Lock()
	if !errors.Is(gotErr, boom) {
		mu.Unlock()
		t.Fatalf("gotErr = %v, want boom", gotErr)
	}
	mu.Unlock()
	if w.Enqueue(AsyncFrame{Binary: true, Data: []byte("c")}) {
		t.Fatal("expected enqueue after write error to return false")
	}
}
