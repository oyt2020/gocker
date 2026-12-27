package shim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func watch(t *testing.T, path string) *Watcher {
	t.Helper()
	w, err := Watch(path)
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	t.Cleanup(w.Close)
	return w
}

// shim이 잠금을 놓을 때까지 기다린다. 그 사이에 번들과 함께 잠금 파일이 지워져도 마찬가지다.
func TestWatcher_WaitsUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shim.lock")
	release, err := Hold(path)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	w := watch(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}

	begin := time.Now()
	time.AfterFunc(80*time.Millisecond, release)
	if err := w.Wait(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if elapsed := time.Since(begin); elapsed < 80*time.Millisecond {
		t.Fatalf("Wait returned after %s, before the lock was released", elapsed)
	}
}

func TestWatcher_TimeoutAndCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shim.lock")
	release, err := Hold(path)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	defer release()
	w := watch(t, path)

	if err := w.Wait(context.Background(), 30*time.Millisecond); err == nil {
		t.Fatalf("expected a timeout while the shim is alive")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Wait(ctx, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v, want context.Canceled", err)
	}
}

// 잠금 파일이 없거나(shim을 쓰지 않은 컨테이너) 아무도 쥐고 있지 않으면(이미 끝났거나 강제로 죽은 shim) 기다리지 않는다
func TestWatcher_NoLiveShim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shim.lock")
	if err := watch(t, path).Wait(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("wait without a lock file: %v", err)
	}

	release, err := Hold(path)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	release()
	w := watch(t, path)
	for range 2 { // 확인한 뒤 잠금을 쥐고 있지 않으므로 여러 번 불러도 된다
		if err := w.Wait(context.Background(), time.Millisecond); err != nil {
			t.Fatalf("wait after the shim ended: %v", err)
		}
	}
	if release, err = Hold(path); err != nil {
		t.Fatalf("a watcher must not keep the lock: %v", err)
	}
	release()
}

func TestHold_OnlyOneShim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shim.lock")
	release, err := Hold(path)
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	defer release()
	if _, err := Hold(path); err == nil {
		t.Fatalf("a second shim must not get the lock")
	}
}
