package trash

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

type flakyReadSeeker struct {
	data     []byte
	pos      int64
	closed   bool
	onRead   func(readCall int, offset int64) error
	calls    *int
	reopenID int
}

func (f *flakyReadSeeker) Read(p []byte) (int, error) {
	if f.closed {
		return 0, os.ErrClosed
	}
	*f.calls++
	if f.onRead != nil {
		if err := f.onRead(*f.calls, f.pos); err != nil {
			return 0, err
		}
	}
	if f.pos >= int64(len(f.data)) {
		return 0, io.EOF
	}
	// Read half chunks on purpose so multiple iterations occur.
	maxN := len(p)
	if maxN > 1024 {
		maxN = 1024
	}
	n := copy(p[:maxN], f.data[f.pos:])
	f.pos += int64(n)
	return n, nil
}

func (f *flakyReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.pos + offset
	case io.SeekEnd:
		next = int64(len(f.data)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative position")
	}
	f.pos = next
	return f.pos, nil
}

func (f *flakyReadSeeker) Close() error {
	f.closed = true
	return nil
}

func TestCopyChunksResilient_RetriesTransientENOMEMAndReopens(t *testing.T) {
	payload := bytes.Repeat([]byte("morphic-9p-chunk-test-"), 4000) // ~88 KB (> 32 KB)
	calls := 0
	opens := 0
	var out bytes.Buffer

	err := copyChunksResilient(context.Background(), func() (copyReadSeeker, error) {
		opens++
		return &flakyReadSeeker{
			data:     payload,
			calls:    &calls,
			reopenID: opens,
			onRead: func(call int, _ int64) error {
				// Fail once on call 3 (recover via Seek), then fail twice on calls 6 & 7 (recover via Reopen + Seek).
				if call == 3 || call == 6 || call == 7 {
					return &os.PathError{Op: "read", Path: "/mnt/i/test.mp4", Err: syscall.ENOMEM}
				}
				return nil
			},
		}, nil
	}, &out, time.Millisecond)
	if err != nil {
		t.Fatalf("copyChunksResilient failed unexpectedly: %v", err)
	}
	if opens != 2 {
		t.Errorf("expected 2 handle opens (1 initial + 1 reopen on consecutive failures), got %d", opens)
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("copied output mismatch: got %d bytes, want %d bytes", out.Len(), len(payload))
	}
}

func TestCopyChunksResilient_StopsOnFatalOrExhaustedErrors(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4096)

	t.Run("fatal non-transient error does not retry", func(t *testing.T) {
		calls := 0
		var out bytes.Buffer
		err := copyChunksResilient(context.Background(), func() (copyReadSeeker, error) {
			return &flakyReadSeeker{
				data:  payload,
				calls: &calls,
				onRead: func(_ int, _ int64) error {
					return syscall.EACCES
				},
			}, nil
		}, &out, time.Millisecond)
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected EACCES, got %v", err)
		}
		if calls != 1 {
			t.Errorf("expected exactly 1 read attempt for fatal error, got %d", calls)
		}
	})

	t.Run("persistent ENOMEM stops after max retries", func(t *testing.T) {
		calls := 0
		var out bytes.Buffer
		err := copyChunksResilient(context.Background(), func() (copyReadSeeker, error) {
			return &flakyReadSeeker{
				data:  payload,
				calls: &calls,
				onRead: func(_ int, _ int64) error {
					return &os.PathError{Op: "read", Path: "/mnt/i/bad.mp4", Err: syscall.ENOMEM}
				},
			}, nil
		}, &out, time.Millisecond)
		if !errors.Is(err, syscall.ENOMEM) {
			t.Fatalf("expected ENOMEM, got %v", err)
		}
		wantCalls := maxCopyChunkRetries + 1
		if calls != wantCalls {
			t.Errorf("expected %d read calls, got %d", wantCalls, calls)
		}
	})
}

func TestMoveToTrash_ConcurrentSamePathSerializesCleanly(t *testing.T) {
	trashDir := t.TempDir()
	t.Setenv("MORPHIC_TRASH_DIR", trashDir)

	srcDir := t.TempDir()
	target := filepath.Join(srcDir, "race_video.mp4")
	if err := os.WriteFile(target, []byte("concurrent payload"), 0o644); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, _, err := MoveToTrash(context.Background(), nil, target, "converter")
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	successes := 0
	failures := 0
	for err := range errs {
		if err == nil {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != workers-1 {
		t.Fatalf("expected 1 success and %d failures, got successes=%d failures=%d", workers-1, successes, failures)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("expected source %s to be deleted", target)
	}

	trashPathMu.Lock()
	remainingLocks := len(trashLocks)
	trashPathMu.Unlock()
	if remainingLocks != 0 {
		t.Errorf("expected trashLocks map to be empty after callers release, got %d entries", remainingLocks)
	}
}
