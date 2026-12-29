package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/runtime"
	"github.com/oyt2020/gocker/pkg/util/ptytest"
)

// chunkReader : 터미널처럼 한 번에 한 덩어리씩 돌려준다
type chunkReader []string

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(*r) == 0 {
		return 0, io.EOF
	}
	n := copy(p, (*r)[0])
	*r = (*r)[1:]
	return n, nil
}

func TestDetachReader(t *testing.T) {
	for name, tt := range map[string]struct {
		input    chunkReader
		want     string
		detached bool
	}{
		"no detach keys":                 {chunkReader{"ls\n", "\x03"}, "ls\n\x03", false},
		"detach keys":                    {chunkReader{"\x10\x11"}, "", true},
		"detach keys one by one":         {chunkReader{"\x10", "\x11"}, "", true},
		"input before is delivered":      {chunkReader{"exit\n\x10\x11"}, "exit\n", true},
		"input after is dropped":         {chunkReader{"\x10\x11rm -rf\n", "more"}, "", true},
		"ctrl-p and another key":         {chunkReader{"\x10", "x\x10y"}, "\x10x\x10y", false},
		"ctrl-p twice, then ctrl-q":      {chunkReader{"\x10\x10", "\x11"}, "\x10", true},
		"ctrl-q alone":                   {chunkReader{"\x11"}, "\x11", false},
		"ctrl-p at the end of the input": {chunkReader{"a\x10"}, "a\x10", false},
	} {
		t.Run(name, func(t *testing.T) {
			var detached atomic.Bool
			got, err := io.ReadAll(newDetachReader(&tt.input, func() { detached.Store(true) }))
			if string(got) != tt.want || err != nil {
				t.Errorf("read %q, %v, want %q", got, err, tt.want)
			}
			if detached.Load() != tt.detached {
				t.Errorf("detached = %v, want %v", detached.Load(), tt.detached)
			}
		})
	}
}

// 분리 키 앞의 입력을 넘기기 전에 분리하면, 붙여넣은 명령이 컨테이너에 도착하지 못한다
func TestDetachReader_DetachesAfterInputIsTaken(t *testing.T) {
	var detached atomic.Bool
	r := newDetachReader(&chunkReader{"exit\n\x10\x11"}, func() { detached.Store(true) })
	buf := make([]byte, 100)
	if n, err := r.Read(buf); string(buf[:n]) != "exit\n" || err != nil {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	if detached.Load() {
		t.Fatal("detached before the input could be sent")
	}
	if n, err := r.Read(buf); n != 0 || err != io.EOF || !detached.Load() {
		t.Fatalf("read = %d, %v, detached = %v", n, err, detached.Load())
	}
}

// 컨테이너가 입력을 읽지 않아 보내는 쪽이 막혀 있어도 분리할 수 있다
func TestDetachReader_DetachesWhileSendingIsBlocked(t *testing.T) {
	pasted := strings.NewReader(strings.Repeat("x", 2<<20) + "\x10\x11")
	detached := make(chan struct{})
	r := newDetachReader(pasted, func() { close(detached) })
	if _, err := r.Read(make([]byte, 1)); err != nil { // 하나를 보낸 뒤 막혀서 더 읽지 않는다
		t.Fatal(err)
	}
	select {
	case <-detached:
	case <-time.After(5 * time.Second):
		t.Fatal("the detach keys were not noticed")
	}
}

// countingReader : 지금까지 읽어 간 양을 센다
type countingReader struct {
	io.Reader
	taken atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.taken.Add(int64(n))
	return n, err
}

// 붙지 못하면 아무도 읽지 않는다. 그때 입력을 가져가면 사용자가 미리 쳐 둔 다음 명령이 사라진다.
func TestDetachReader_LeavesInputUntilRead(t *testing.T) {
	input := &countingReader{Reader: strings.NewReader("next command\n")}
	r := newDetachReader(input, func() {})
	time.Sleep(20 * time.Millisecond)
	if taken := input.taken.Load(); taken != 0 {
		t.Fatalf("%d bytes were taken before anyone asked", taken)
	}
	if got, err := io.ReadAll(r); string(got) != "next command\n" || err != nil {
		t.Fatalf("read %q, %v", got, err)
	}
}

// 큰 파일을 입력으로 주어도 메모리에 모두 쌓지 않고, 잃어버리지도 않는다
func TestDetachReader_LimitsPendingInput(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789abcdef"), (maxPendingInput+1<<20)/16)
	input := &countingReader{Reader: bytes.NewReader(want)}
	r := newDetachReader(input, func() {})
	first := make([]byte, 1)
	if _, err := r.Read(first); err != nil {
		t.Fatal(err)
	}
	for before := int64(-1); before != input.taken.Load(); time.Sleep(50 * time.Millisecond) { // 더 읽지 않을 때까지
		before = input.taken.Load()
	}
	if taken := input.taken.Load(); taken > maxPendingInput+16*1024 {
		t.Fatalf("read %d bytes ahead", taken)
	}
	if rest, err := io.ReadAll(r); !bytes.Equal(append(first, rest...), want) || err != nil {
		t.Fatalf("read %d of %d bytes, %v", 1+len(rest), len(want), err)
	}
}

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

const (
	ttyBox   = "aaaaaaaaaaaa"
	plainBox = "bbbbbbbbbbbb"
)

func attachable() *mockRuntime {
	return &mockRuntime{containers: []*runtime.ContainerMetadata{
		{ID: ttyBox, State: runtime.StateRunning, Terminal: true},
		{ID: plainBox, State: runtime.StateRunning},
	}}
}

// 붙어 있는 동안 사용자의 터미널은 raw 모드이고 크기가 전달된다. 어떻게 끝나든 원래대로 돌아온다.
func TestTerminalModeIsRestored(t *testing.T) {
	for name, args := range map[string][]string{
		"attach": {"attach", ttyBox},
		"run -t": {"run", "-t", "alpine", "sh"},
	} {
		for how, result := range map[string]error{"ended": nil, "failed": errors.New("boom")} {
			t.Run(name+" "+how, func(t *testing.T) {
				tty, resize := userTerminal(t)
				resize(100, 30)
				before := modeOf(t, tty)

				called := false
				rt := attachable()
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
	for _, args := range [][]string{{"attach", ttyBox}, {"attach", plainBox}, {"run", "-t", "alpine", "sh"}} {
		rt := attachable()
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

// reusedNameRuntime : 처음 조회한 직후에 컨테이너 A가 사라지고, 같은 이름과 ID로 만든 B를 찾게 되는 런타임
type reusedNameRuntime struct {
	*mockRuntime
	attached *runtime.ContainerMetadata
}

func (r *reusedNameRuntime) Get(ctx context.Context, ref string) (*runtime.ContainerMetadata, error) {
	found := r.containers[0]
	r.containers = []*runtime.ContainerMetadata{{
		ID: found.ID, Name: found.Name, CreatedAt: found.CreatedAt.Add(time.Second), Terminal: true, State: runtime.StateRunning,
	}}
	return found, nil
}

func (r *reusedNameRuntime) Attach(ctx context.Context, target *runtime.ContainerMetadata, opts runtime.AttachOptions) (runtime.AttachResult, error) {
	r.attached = target
	return r.mockRuntime.Attach(ctx, target, opts)
}

// 터미널 설정을 확인한 바로 그 컨테이너를 런타임에 넘긴다. 무엇으로 지정했든 다시 찾지 않는다.
// 넘긴 컨테이너가 그 사이에 바뀌었는지는 런타임이 확인한다 (runtime의 TestAttach_ReusedID).
func TestAttach_NameReused(t *testing.T) {
	for _, ref := range []string{"box", ttyBox[:4], ttyBox} {
		a := &runtime.ContainerMetadata{ID: ttyBox, Name: "box", CreatedAt: time.Now(), Terminal: true, State: runtime.StateRunning}
		rt := &reusedNameRuntime{mockRuntime: &mockRuntime{containers: []*runtime.ContainerMetadata{a}}}
		err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), []string{"attach", ref})
		if err != nil || rt.attached != a {
			t.Errorf("attach %s: attached to %+v, %v; want the container found first", ref, rt.attached, err)
		}
	}
}

func TestDispatcher_Attach(t *testing.T) {
	ctx := context.Background()
	rt := attachable()
	d := NewDispatcher(rt, localImages(), nil)
	for _, id := range []string{ttyBox, plainBox} {
		if err := d.Execute(ctx, []string{"attach", id}); err != nil {
			t.Errorf("attach %s: %v", id, err)
		}
		opts := rt.attachOpts[id]
		if opts.Stdout != os.Stdout || opts.Stderr != os.Stderr {
			t.Errorf("%s: the output must go to the user", id)
		}
		if (opts.Stdin != nil) != (id == ttyBox) { // 터미널이 없으면 입력을 받지 않으므로 사용자의 입력을 가로채지 않는다
			t.Errorf("%s: stdin = %v", id, opts.Stdin)
		}
	}

	rt.attachOpts = nil
	for _, args := range [][]string{{"attach"}, {"attach", ttyBox, plainBox}, {"attach", "no-such-box"}} {
		if err := d.Execute(ctx, args); err == nil || rt.attachOpts != nil {
			t.Errorf("%v must be rejected before attaching, err=%v", args, err)
		}
	}

	// 붙지 못한 이유를 알려 준다
	for reason, want := range map[error]string{
		runtime.ErrNotRunning:    "실행 중이 아닙니다",
		runtime.ErrNotAttachable: "포그라운드",
		runtime.ErrDisconnected:  "끊겼습니다",
		errors.New("boom"):       "boom",
	} {
		rt.connected = func(context.Context, <-chan runtime.TerminalSize) error { return fmt.Errorf("container: %w", reason) }
		if err := d.Execute(ctx, []string{"attach", plainBox}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: message = %v, want %q", reason, err, want)
		}
	}
}
