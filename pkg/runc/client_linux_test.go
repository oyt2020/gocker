//go:build linux

package runc

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 터미널이 보내는 신호(Ctrl+C, 창이 닫힘)는 gocker의 프로세스 그룹 전체에 간다. 정리 중인 runc가 함께 죽지 않도록 다른 그룹에서 실행한다.
func TestClient_RunsRuncInItsOwnProcessGroup(t *testing.T) {
	// 자신의 프로세스 그룹을 pid 자리에 적어 돌려주는 가짜 runc (/proc/<pid>/stat의 다섯 번째 값이 프로세스 그룹이다)
	fake := filepath.Join(t.TempDir(), "runc")
	script := "#!/bin/sh\nread -r _ _ _ _ pgrp _ < /proc/$$/stat\necho \"{\\\"status\\\":\\\"running\\\",\\\"pid\\\":$pgrp}\"\n"
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatalf("write fake runc: %v", err)
	}

	state, err := NewRuncClient(fake).State(context.Background(), "abcdef012345")
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if state.Pid <= 0 || state.Pid == syscall.Getpgrp() {
		t.Fatalf("runc process group = %d, want one other than gocker's %d", state.Pid, syscall.Getpgrp())
	}
}
