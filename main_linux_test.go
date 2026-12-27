package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

func hangup(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
}

func canceledWithin(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(d):
		return false
	}
}

// 터미널 창이 닫히면 SIGHUP이 연달아 온다. 첫 번째에 ctx가 취소되고, 정리하는 동안 더 와도 죽지 않는다.
func TestSignalContext_SurvivesRepeatedHangup(t *testing.T) {
	ctx := signalContext()
	hangup(t)
	if !canceledWithin(ctx, 5*time.Second) {
		t.Fatal("SIGHUP must cancel the context")
	}
	for range 3 {
		hangup(t) // 기본 동작으로 되돌아갔으면 테스트 프로세스가 여기서 죽는다
		time.Sleep(10 * time.Millisecond)
	}
}

// nohup으로 실행한 gocker는 터미널 창이 닫혀도 하던 일을 계속한다
func TestSignalContext_KeepsIgnoringHangup(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	defer func() { // signal.Reset은 무시 상태를 풀지 않으므로, 한 번 받겠다고 했다가 그만두어 기본 동작으로 되돌린다
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGHUP)
		signal.Stop(c)
	}()

	ctx := signalContext()
	hangup(t)
	if canceledWithin(ctx, 50*time.Millisecond) {
		t.Fatal("an ignored SIGHUP must not cancel the context")
	}
}
