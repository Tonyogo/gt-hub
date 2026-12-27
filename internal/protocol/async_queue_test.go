package protocol

import (
	"bytes"
	"context"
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

func TestAsyncWriterPriorityDrainsBeforeNormalAndDedicatedHeadroom(t *testing.T) {
	gate := make(chan struct{})
	firstStarted := make(chan struct{}, 1)
	var mu sync.Mutex
	var got []string

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes:             10,
		EnablePriority:       true,
		HighPriorityMaxBytes: 6,
		WriteFn: func(f AsyncFrame) error {
			mu.Lock()
			first := len(got) == 0
			mu.Unlock()
			if first {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				<-gate
			}
			mu.Lock()
			got = append(got, string(f.Data))
			mu.Unlock()
			return nil
		},
	})

	// 1. Trigger drainLoop with a normal frame held at gate.
	if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte("n0")}) {
		t.Fatal("enqueue n0 failed")
	}
	<-firstStarted

	// 2. Fill normal queue up to MaxBytes=10 and verify normal saturation does not block EnqueuePriority headroom.
	if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte("1234567890")}) {
		t.Fatal("enqueue n1 failed")
	}
	if w.Enqueue(AsyncFrame{Binary: true, Data: []byte("x")}) {
		t.Fatal("expected normal queue overflow to return false")
	}
	if !w.EnqueuePriority(AsyncFrame{Binary: true, Data: []byte("hi1")}) {
		t.Fatal("expected high priority queue to succeed while normal queue is full")
	}
	if !w.EnqueuePriority(AsyncFrame{Binary: true, Data: []byte("hi2")}) {
		t.Fatal("expected second high priority frame within HighPriorityMaxBytes=6")
	}
	if w.EnqueuePriority(AsyncFrame{Binary: true, Data: []byte("hi3")}) {
		t.Fatal("expected high priority overflow beyond HighPriorityMaxBytes=6")
	}
	if want := int64(10 + 3 + 3); w.BufferedBytes() != want {
		t.Fatalf("BufferedBytes() = %d, want %d", w.BufferedBytes(), want)
	}

	close(gate)
	w.Close(true)
	w.Wait()

	mu.Lock()
	defer mu.Unlock()
	wantOrder := []string{"n0", "hi1", "hi2", "1234567890"}
	if len(got) != len(wantOrder) {
		t.Fatalf("got order %v, want %v", got, wantOrder)
	}
	for i := range wantOrder {
		if got[i] != wantOrder[i] {
			t.Fatalf("frame %d = %q, want %q (all=%v)", i, got[i], wantOrder[i], got)
		}
	}
	if w.BufferedBytes() != 0 {
		t.Fatalf("expected BufferedBytes() == 0 after drain, got %d", w.BufferedBytes())
	}
}

func TestAsyncWriterEnqueueWaitBackpressureAndCancel(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var written atomic.Int32

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 12,
		WriteFn: func(f AsyncFrame) error {
			if written.Add(1) == 1 {
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
			}
			return nil
		},
	})

	if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte("init")}) {
		t.Fatal("init enqueue failed")
	}
	<-started

	// Fill up to limit (12 - reserve 4 = 8)
	if !w.EnqueueWait(context.Background(), AsyncFrame{Binary: true, Data: []byte("12345678")}, 4) {
		t.Fatal("first EnqueueWait failed")
	}

	// Control frame inside reserved headroom (4 bytes) succeeds immediately without blocking.
	if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte("end!")}) {
		t.Fatal("expected control enqueue within reserve headroom to succeed")
	}

	// Another bulk frame must block until ctx cancels or gate opens.
	cCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if w.EnqueueWait(cCtx, AsyncFrame{Binary: true, Data: []byte("wait")}, 4) {
		t.Fatal("expected EnqueueWait to fail on context timeout while full")
	}

	// Now unblock drain while a blocked EnqueueWait waits.
	waitDone := make(chan bool, 1)
	go func() {
		waitDone <- w.EnqueueWait(context.Background(), AsyncFrame{Binary: true, Data: []byte("next")}, 4)
	}()
	time.Sleep(20 * time.Millisecond)
	close(gate)

	select {
	case ok := <-waitDone:
		if !ok {
			t.Fatal("expected EnqueueWait to resume and succeed after space freed")
		}
	case <-time.After(time.Second):
		t.Fatal("EnqueueWait did not wake up after drain")
	}
	w.Close(true)
	w.Wait()
}
