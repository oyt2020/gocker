package runtime

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/util/ptytest"
)

// useRealPTY : 가짜 runc가 만드는 컨테이너에 파이프 대신 실제 PTY를 준다. 반환한 함수는 컨테이너 쪽(slave)을 돌려준다.
func (e *testEnv) useRealPTY(t *testing.T) (slave func() *os.File) {
	t.Helper()
	master, path := ptytest.Open(t)
	containerEnd := ptytest.OpenSlave(t, path)
	e.runc.newPTY = func() (*os.File, *os.File) { return master, containerEnd }
	return func() *os.File { return containerEnd }
}

func sizeOf(t *testing.T, tty *os.File) TerminalSize {
	t.Helper()
	ws, err := unix.IoctlGetWinsize(int(tty.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		t.Fatalf("get terminal size: %v", err)
	}
	return TerminalSize{Cols: ws.Col, Rows: ws.Row}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// screen : 사용자가 보는 화면. 출력이 나오는 동안에도 읽을 수 있다.
type screen struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// readLine : 컨테이너가 터미널에서 한 줄을 읽는다
func readLine(t *testing.T, slave *os.File) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 100)
		n, _ := slave.Read(buf)
		got <- string(buf[:n])
	}()
	select {
	case line := <-got:
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("the input did not reach the container")
		return ""
	}
}

// 포그라운드 run -t: 프로그램이 시작할 때 이미 사용자 터미널과 크기가 같고, 창 크기를 바꾸면 따라간다
func TestRun_TerminalFollowsUserTerminal(t *testing.T) {
	e := newTestEnv(t)
	slave := e.useRealPTY(t)
	e.runc.holdOutput, e.runc.keepRunning = true, true
	e.reaper.keepRunning()
	var atStart TerminalSize
	started := make(chan struct{})
	e.runc.onStart = func() { atStart = sizeOf(t, slave()); close(started) }

	sizes := make(chan TerminalSize, 1)
	sizes <- TerminalSize{Cols: 100, Rows: 30}
	var out screen
	done := make(chan error, 1)
	go func() {
		_, err := e.rt.Run(context.Background(), RunOptions{
			CreateOptions: CreateOptions{Terminal: true},
			Stdin:         strings.NewReader("typed\n"),
			Stdout:        &out,
			TerminalSizes: sizes,
		})
		done <- err
	}()
	<-started
	if atStart != (TerminalSize{Cols: 100, Rows: 30}) {
		t.Errorf("size when the program started = %v", atStart)
	}
	if line := readLine(t, slave()); line != "typed\n" {
		t.Errorf("the container read %q", line)
	}
	sizes <- TerminalSize{Cols: 120, Rows: 40}
	waitFor(t, "the new size", func() bool { return sizeOf(t, slave()) == TerminalSize{Cols: 120, Rows: 40} })

	e.reaper.release(0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after the container ended")
	}
}
