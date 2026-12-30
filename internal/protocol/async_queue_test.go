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

func TestAsyncWriterRingBufferWrapGrowAndShrink(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var mu sync.Mutex
	var got []int

	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024 * 1024,
		WriteFn: func(f AsyncFrame) error {
			if len(got) == 0 {
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
			}
			mu.Lock()
			v := int(f.Data[0])<<8 | int(f.Data[1])
			got = append(got, v)
			mu.Unlock()
			return nil
		},
	})

	// Seed first frame so drainLoop pauses at gate while queue grows past 1024 and wraps.
	if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte{0, 0}}) {
		t.Fatal("enqueue seed failed")
	}
	<-started

	const total = 2000
	for i := 1; i < total; i++ {
		if !w.Enqueue(AsyncFrame{Binary: true, Data: []byte{byte(i >> 8), byte(i)}}) {
			t.Fatalf("enqueue %d failed", i)
		}
	}

	w.mu.Lock()
	capBeforeDrain := len(w.queue.buf)
	w.mu.Unlock()
	if capBeforeDrain <= 1024 {
		t.Fatalf("expected ring capacity > 1024 under load, got %d", capBeforeDrain)
	}

	close(gate)
	w.Close(true)
	w.Wait()

	mu.Lock()
	if len(got) != total {
		mu.Unlock()
		t.Fatalf("got %d frames, want %d", len(got), total)
	}
	for i := 0; i < total; i++ {
		if got[i] != i {
			mu.Unlock()
			t.Fatalf("frame %d = %d, want %d", i, got[i], i)
		}
	}
	mu.Unlock()

	w.mu.Lock()
	capAfterDrain := len(w.queue.buf)
	w.mu.Unlock()
	if capAfterDrain != 0 {
		t.Fatalf("expected ring buffer shrunk to nil after empty drain, got cap %d", capAfterDrain)
	}
}

func TestAsyncWriterOwnedReleaseContracts(t *testing.T) {
	// 1. Normal drain invokes Release exactly once after WriteFn.
	var written atomic.Int32
	var released atomic.Int32
	w1 := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024,
		WriteFn: func(f AsyncFrame) error {
			written.Add(1)
			return nil
		},
	})
	for i := 0; i < 4; i++ {
		var relOnce atomic.Int32
		ok := w1.EnqueueOwned(AsyncFrame{
			Binary: true,
			Data:   []byte("abcd"),
			Release: func() {
				if written.Load() == 0 {
					t.Error("Release called before WriteFn")
				}
				if relOnce.Add(1) != 1 {
					t.Error("Release called more than once")
				}
				released.Add(1)
			},
		})
		if !ok {
			t.Fatalf("EnqueueOwned %d failed", i)
		}
	}
	// Overflow must return false and NOT call Release.
	var overflowRel atomic.Int32
	if w1.EnqueueOwned(AsyncFrame{
		Binary:  true,
		Data:    make([]byte, 2048),
		Release: func() { overflowRel.Add(1) },
	}) {
		t.Fatal("expected overflow EnqueueOwned to return false")
	}
	if overflowRel.Load() != 0 {
		t.Fatalf("overflow EnqueueOwned must not invoke Release, got %d", overflowRel.Load())
	}
	w1.Close(true)
	w1.Wait()
	if released.Load() != 4 {
		t.Fatalf("released = %d, want 4", released.Load())
	}
	// Post-close enqueue must return false and NOT call Release.
	var postCloseRel atomic.Int32
	if w1.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("x"), Release: func() { postCloseRel.Add(1) }}) {
		t.Fatal("expected post-close EnqueueOwned to return false")
	}
	if postCloseRel.Load() != 0 {
		t.Fatalf("post-close EnqueueOwned must not invoke Release, got %d", postCloseRel.Load())
	}

	// 2. Close(false) invokes Release once for every dropped frame.
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var dropRel atomic.Int32
	w2 := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024,
		WriteFn: func(f AsyncFrame) error {
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
			return nil
		},
		OnAbort: func() { close(gate) },
	})
	w2.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("in-flight"), Release: func() { dropRel.Add(1) }})
	<-started
	w2.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("drop-1"), Release: func() { dropRel.Add(1) }})
	w2.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("drop-2"), Release: func() { dropRel.Add(1) }})
	w2.Close(false)
	w2.Wait()
	if dropRel.Load() != 3 {
		t.Fatalf("Close(false) released = %d, want 3", dropRel.Load())
	}

	// 3. Write error invokes Release once for the failed frame and every queued frame.
	var errRel atomic.Int32
	w3 := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 1024,
		WriteFn: func(f AsyncFrame) error {
			return errors.New("write boom")
		},
	})
	w3.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("err-1"), Release: func() { errRel.Add(1) }})
	w3.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("err-2"), Release: func() { errRel.Add(1) }})
	w3.EnqueueOwned(AsyncFrame{Binary: true, Data: []byte("err-3"), Release: func() { errRel.Add(1) }})
	w3.Wait()
	if errRel.Load() != 3 {
		t.Fatalf("write error released = %d, want 3", errRel.Load())
	}
}

func TestAsyncWriterEnqueueWaitOwnedMultiProducerRace(t *testing.T) {
	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 4096,
		WriteFn: func(f AsyncFrame) error {
			time.Sleep(100 * time.Microsecond)
			return nil
		},
	})
	var released atomic.Int64
	var sent atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 16; i++ {
				pb := AcquireProxyFrameBuf()
				if w.EnqueueWaitOwned(context.Background(), AsyncFrame{
					Binary:  true,
					Data:    pb.Buf[:256],
					Release: func() { released.Add(1); pb.Release() },
				}, 256) {
					sent.Add(1)
				} else {
					pb.Release()
				}
			}
		}()
	}
	wg.Wait()
	w.Close(true)
	w.Wait()
	if sent.Load() != 128 || released.Load() != sent.Load() {
		t.Fatalf("sent=%d released=%d, want 128/128", sent.Load(), released.Load())
	}
}

func TestWriteWatchdog(t *testing.T) {
	var fired atomic.Int32
	wd := NewWriteWatchdog(25*time.Millisecond, func() {
		fired.Add(1)
	})
	// Rapid arm/disarm must never fire.
	for i := 0; i < 50; i++ {
		wd.Arm()
		time.Sleep(1 * time.Millisecond)
		wd.Disarm()
	}
	time.Sleep(40 * time.Millisecond)
	if fired.Load() != 0 {
		t.Fatalf("expected 0 watchdog fires on rapid arm/disarm, got %d", fired.Load())
	}

	// Stalled write must fire once.
	wd.Arm()
	time.Sleep(55 * time.Millisecond)
	wd.Disarm()
	if fired.Load() != 1 {
		t.Fatalf("expected 1 watchdog fire on stalled write, got %d", fired.Load())
	}

	// Guard against stale deadline firing after disarm + re-arm.
	wd.deadlineNs.Store(time.Now().Add(time.Hour).UnixNano())
	wd.fire()
	if fired.Load() != 1 {
		t.Fatalf("expected future deadline not to fire, got %d", fired.Load())
	}
}

func BenchmarkAsyncWriterEnqueueWaitOwned(b *testing.B) {
	w := NewAsyncWriter(AsyncWriterOptions{
		MaxBytes: 64 * 1024 * 1024,
		WriteFn: func(f AsyncFrame) error {
			return nil
		},
	})
	defer func() {
		w.Close(true)
		w.Wait()
	}()
	ctx := context.Background()
	b.SetBytes(64 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pb := AcquireProxyFrameBuf()
		if !w.EnqueueWaitOwned(ctx, AsyncFrame{
			Binary:  true,
			Data:    pb.Buf[:64*1024],
			Release: pb.ReleaseFn(),
		}, 512*1024) {
			pb.Release()
			b.Fatal("EnqueueWaitOwned failed")
		}
	}
}
