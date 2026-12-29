//go:build linux

package reaper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func childOf(t *testing.T, pid int) Child {
	t.Helper()
	c, err := New().Child(pid)
	if err != nil {
		t.Fatalf("child %d: %v", pid, err)
	}
	return c
}

func waitWithTimeout(c Child) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Wait(ctx)
}

func TestWait_ExitCode(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 7")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	code, err := waitWithTimeout(childOf(t, cmd.Process.Pid))
	if err != nil || code != 7 {
		t.Fatalf("Wait = %d, %v; want 7", code, err)
	}
}

func TestWait_SignaledIs128PlusSignal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "kill -TERM $$")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	code, err := waitWithTimeout(childOf(t, cmd.Process.Pid))
	if err != nil || code != 128+15 {
		t.Fatalf("Wait = %d, %v; want 143", code, err)
	}
}

// runc create와 같은 상황: 부모(sh)가 먼저 종료해 고아가 된 손자 프로세스를 입양하고 종료 코드를 수거한다
func TestAdopt_ReapsOrphanedGrandchild(t *testing.T) {
	r := New()
	if err := r.Adopt(); err != nil {
		t.Fatalf("adopt: %v", err)
	}

	// sh는 백그라운드 프로세스의 PID만 출력하고 곧바로 종료한다 (손자의 출력은 파이프에서 분리)
	out, err := exec.Command("sh", "-c", "(sleep 0.3; exit 9) >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", out, err)
	}

	code, err := waitWithTimeout(childOf(t, pid))
	if err != nil || code != 9 {
		t.Fatalf("Wait(orphan) = %d, %v; want 9", code, err)
	}
}

func TestSignal_ReachesChild(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	c := childOf(t, cmd.Process.Pid)
	if err := c.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	code, err := waitWithTimeout(c)
	if err != nil || code != 128+15 {
		t.Fatalf("Wait = %d, %v; want 143", code, err)
	}
	// 이미 끝난 프로세스에 보내는 것은 실패가 아니다
	if err := c.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("signal after exit: %v", err)
	}
	// 0이나 음수가 들어가면 프로세스 그룹 전체에 신호가 간다
	for _, bad := range []int{0, -1} {
		if _, err := New().Child(bad); err == nil {
			t.Fatalf("Child(%d) must be rejected", bad)
		}
	}
}

func TestWait_NotAChild(t *testing.T) {
	_, err := waitWithTimeout(childOf(t, 1))
	if !errors.Is(err, unix.ECHILD) || !strings.Contains(err.Error(), "process 1:") {
		t.Fatalf("wait error = %v, want ECHILD for process 1", err)
	}
}

func TestWait_ContextCancel(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := childOf(t, cmd.Process.Pid).Wait(ctx); err == nil {
		t.Fatalf("expected context error")
	}
}

// 수거한 PID를 다른 프로세스가 물려받아도, 잡아 둔 프로세스에 보낸 신호는 그 프로세스에 가지 않는다
func TestSignal_DoesNotReachReusedPID(t *testing.T) {
	const lastPID = "/proc/sys/kernel/ns_last_pid" // 다음에 만드는 프로세스의 PID를 정할 수 있다
	if f, err := os.OpenFile(lastPID, os.O_WRONLY, 0); err != nil {
		t.Skipf("needs root: %v", err)
	} else {
		_ = f.Close()
	}

	first := exec.Command("true")
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	pid := first.Process.Pid
	c := childOf(t, pid)
	if _, err := waitWithTimeout(c); err != nil {
		t.Fatal(err)
	}

	for range 100 { // 그 사이에 다른 프로세스가 PID를 가져갈 수 있어 여러 번 시도한다
		if err := os.WriteFile(lastPID, []byte(strconv.Itoa(pid-1)), 0); err != nil {
			t.Skipf("set the next pid: %v", err)
		}
		other := exec.Command("sleep", "30")
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		reused := other.Process.Pid == pid
		if reused {
			if err := c.Signal(syscall.SIGTERM); err != nil {
				t.Errorf("signal: %v", err)
			}
		}
		_ = other.Process.Kill()
		state, err := other.Process.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if reused {
			if sig := state.Sys().(syscall.WaitStatus).Signal(); sig != syscall.SIGKILL {
				t.Errorf("the process that reused pid %d was ended by %v", pid, sig)
			}
			return
		}
	}
	t.Skip("the pid was not reused")
}
