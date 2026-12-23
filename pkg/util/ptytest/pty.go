//go:build linux

// Package ptytest 가상 터미널을 다루는 코드를 실제 PTY로 테스트하기 위한 도우미
package ptytest

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// Open : PTY를 하나 만들어 master와, slave를 열 경로를 반환한다 (실제로는 runc나 터미널 프로그램이 하는 일)
func Open(t testing.TB) (master *os.File, slavePath string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pty: %v", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pty number: %v", err)
	}
	return master, fmt.Sprintf("/dev/pts/%d", n)
}

// OpenSlave : 터미널에서 실행되는 프로그램처럼 slave를 연다
func OpenSlave(t testing.TB, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty slave: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}
