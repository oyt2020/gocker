//go:build linux

package reaper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// signalExitBase 시그널로 종료된 프로세스의 종료 코드 기준값 (128 + 시그널 번호)
const signalExitBase = 128

type subreaper struct{}

// New : prctl(PR_SET_CHILD_SUBREAPER) + os.Process 기반 Reaper 생성
func New() Reaper {
	return subreaper{}
}

// Adopt : subreaper 속성은 스레드가 아닌 프로세스 단위로 적용되므로 어느 고루틴에서 불러도 된다.
func (subreaper) Adopt() error {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_CHILD_SUBREAPER): %w", err)
	}
	return nil
}

// child : os.Process가 신호와 수거가 겹치는 문제를 처리해 준다.
//   - 커널 5.4부터는 pidfd로 신호를 보내고 기다린다. pidfd는 처음 잡은 프로세스만 가리킨다.
//   - pidfd를 쓸 수 없으면 끝난 것을 확인만 하고(waitid, WNOWAIT) "끝남"으로 표시한 뒤, 보내는 중인 신호가 있으면 마치기를 기다려 수거한다.
//     표시한 뒤에는 신호를 보내지 않으므로 재사용된 PID에 신호가 가지 않는다.
//
// process.Release는 부르지 않는다. Pid를 -1로 바꾸는데, pidfd를 쓸 수 없을 때 Signal과 겹치면 모든 프로세스에 신호를 보내게 된다(kill -1).
type child struct {
	process *os.Process
	pid     int
}

func (subreaper) Child(pid int) (Child, error) {
	if pid <= 0 { // 0과 음수는 프로세스 그룹 전체를 뜻한다
		return nil, fmt.Errorf("invalid pid %d", pid)
	}
	process, err := os.FindProcess(pid) // 없는 프로세스여도 에러가 아니다. 그때는 Wait가 에러를 반환한다
	if err != nil {
		return nil, fmt.Errorf("find process %d: %w", pid, err)
	}
	return child{process, pid}, nil
}

type waitResult struct {
	exitCode int
	err      error
}

// Wait : 이 프로세스만 기다리므로 os/exec가 실행한 다른 자식(runc 명령)의 종료 상태를 가로채지 않는다. 수거하면 pidfd도 닫힌다.
//
// ctx가 취소되면 즉시 반환하지만, 기다리는 시스템 콜은 깨울 수 없어 대기 고루틴은 프로세스가 끝날 때까지 남는다.
func (c child) Wait(ctx context.Context) (int, error) {
	ch := make(chan waitResult, 1)
	go func() {
		state, err := c.process.Wait()
		if err != nil {
			if errors.Is(err, unix.ECHILD) {
				err = fmt.Errorf("%w (process is not a child of gocker: not adopted, or already reaped)", err)
			}
			ch <- waitResult{-1, fmt.Errorf("wait for process %d: %w", c.pid, err)}
			return
		}
		ch <- waitResult{exitCodeOf(state.Sys().(syscall.WaitStatus)), nil}
	}()

	select {
	case res := <-ch:
		return res.exitCode, res.err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (c child) Signal(sig syscall.Signal) error {
	if err := c.process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("send %s to process %d: %w", unix.SignalName(sig), c.pid, err)
	}
	return nil
}

// exitCodeOf : wait 상태를 종료 코드로 변환한다
func exitCodeOf(ws syscall.WaitStatus) int {
	if ws.Signaled() {
		return signalExitBase + int(ws.Signal())
	}
	return ws.ExitStatus()
}
