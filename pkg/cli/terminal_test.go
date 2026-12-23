package cli

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/runtime"
	"github.com/oyt2020/gocker/pkg/util/ptytest"
)

// userTerminal : 표준 입력을 실제 터미널로 바꾼다. 크기를 바꾸는 함수를 함께 돌려준다.
// 표준 출력은 터미널이 아니게 한다. 개발자가 터미널에서 go test를 실행하면 그 창의 크기를 따라가게 되기 때문이다.
func userTerminal(t *testing.T) (tty *os.File, resize func(cols, rows uint16)) {
	t.Helper()
	master, path := ptytest.Open(t)
	tty = ptytest.OpenSlave(t, path)
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = tty, null
	t.Cleanup(func() {
		os.Stdin, os.Stdout = stdin, stdout
		_ = null.Close()
		_ = master.Close()
	})
	return tty, func(cols, rows uint16) {
		if err := unix.IoctlSetWinsize(int(tty.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows}); err != nil {
			t.Fatal(err)
		}
	}
}

func modeOf(t *testing.T, tty *os.File) unix.Termios {
	t.Helper()
	mode, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return *mode
}

func nextSize(t *testing.T, sizes <-chan runtime.TerminalSize) runtime.TerminalSize {
	t.Helper()
	select {
	case size := <-sizes:
		return size
	case <-time.After(5 * time.Second):
		t.Fatal("no terminal size")
		return runtime.TerminalSize{}
	}
}

func TestTerminalSizes(t *testing.T) {
	tty, resize := userTerminal(t)
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	if sizes := terminalSizes(file); sizes != nil {
		t.Error("a file has no size to follow")
	}
	resize(0, 0)
	if sizes := terminalSizes(file, tty); len(sizes) != 0 { // script처럼 크기를 정하지 않은 터미널
		t.Errorf("an unknown size must not be sent, got %v", <-sizes)
	}

	resize(100, 30)
	sizes := terminalSizes(file, tty)
	if len(sizes) != 1 { // 컨테이너를 시작하기 전에 맞출 수 있도록 바로 들어 있어야 한다
		t.Fatal("the current size must be available at once")
	}
	if size := nextSize(t, sizes); size != (runtime.TerminalSize{Cols: 100, Rows: 30}) {
		t.Errorf("size = %v", size)
	}
	resize(120, 40)
	_ = syscall.Kill(os.Getpid(), syscall.SIGWINCH) // 실제로는 커널이 터미널의 프로세스에 보낸다
	if size := nextSize(t, sizes); size != (runtime.TerminalSize{Cols: 120, Rows: 40}) {
		t.Errorf("size after the change = %v", size)
	}
}

// 컨테이너가 실행되는 동안 사용자의 터미널은 raw 모드이고 크기가 전달된다. 어떻게 끝나든 원래대로 돌아온다.
func TestTerminalModeIsRestored(t *testing.T) {
	for name, args := range map[string][]string{
		"run -t": {"run", "-t", "alpine", "sh"},
	} {
		for how, result := range map[string]error{"ended": nil, "failed": errors.New("boom")} {
			t.Run(name+" "+how, func(t *testing.T) {
				tty, resize := userTerminal(t)
				resize(100, 30)
				before := modeOf(t, tty)

				called := false
				rt := &mockRuntime{}
				rt.connected = func(_ context.Context, sizes <-chan runtime.TerminalSize) error {
					called = true
					if modeOf(t, tty).Lflag&unix.ICANON != 0 {
						t.Error("the terminal must be in raw mode")
					}
					if size := nextSize(t, sizes); size != (runtime.TerminalSize{Cols: 100, Rows: 30}) {
						t.Errorf("size = %v", size)
					}
					return result
				}
				err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), args)
				if !errors.Is(err, result) || !called {
					t.Errorf("err = %v, called = %v", err, called)
				}
				if modeOf(t, tty) != before {
					t.Error("the terminal mode was not restored")
				}
			})
		}
	}
}

// 출력을 받던 쪽이 먼저 끝나면(`| head`) SIGPIPE로 죽지 않고 취소된다. 그래야 컨테이너와 터미널을 정리할 수 있다.
func TestBrokenPipeCancels(t *testing.T) {
	for _, args := range [][]string{{"run", "-t", "alpine", "sh"}} {
		rt := &mockRuntime{}
		rt.connected = func(ctx context.Context, _ <-chan runtime.TerminalSize) error {
			_ = syscall.Kill(os.Getpid(), syscall.SIGPIPE)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("the context was not canceled")
			}
		}
		if err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}
