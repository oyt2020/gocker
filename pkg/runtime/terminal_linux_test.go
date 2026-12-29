package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/logs"
	"github.com/oyt2020/gocker/pkg/runc"
	"github.com/oyt2020/gocker/pkg/store"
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

// find : 붙기 전에 컨테이너를 찾는다 (CLI가 하는 일)
func (e *testEnv) find(t *testing.T, ref string) *ContainerMetadata {
	t.Helper()
	meta, err := e.rt.Get(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

// attached : 붙어 있는 사용자 한 명
type attached struct {
	stdout, stderr screen
	keyboard       *io.PipeWriter
	sizes          chan TerminalSize
	leave          context.CancelFunc
	result         chan AttachResult
	err            error // result를 받은 뒤에 읽는다
}

func (e *testEnv) attach(t *testing.T, id string) *attached {
	t.Helper()
	target := e.find(t, id)
	ctx, cancel := context.WithCancel(context.Background())
	stdin, keyboard := io.Pipe()
	a := &attached{keyboard: keyboard, sizes: make(chan TerminalSize, 1), leave: cancel, result: make(chan AttachResult, 1)}
	a.sizes <- TerminalSize{Cols: 100, Rows: 30}
	t.Cleanup(func() { cancel(); _ = keyboard.Close() })
	go func() {
		var result AttachResult
		result, a.err = e.rt.Attach(ctx, target, AttachOptions{
			Stdin: stdin, TerminalSizes: a.sizes, Stdout: &a.stdout, Stderr: &a.stderr,
		})
		a.result <- result
	}()
	return a
}

func (a *attached) wait(t *testing.T) AttachResult {
	t.Helper()
	select {
	case result := <-a.result:
		if a.err != nil {
			t.Fatalf("attach: %v", a.err)
		}
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not return")
		return AttachResult{}
	}
}

// 가상 터미널이 있는 컨테이너에 붙으면 입력과 크기가 전달되고 출력이 보인다. 빠져나와도 컨테이너는 계속 실행되고 다시 붙을 수 있다.
func TestAttach_Terminal(t *testing.T) {
	e := liveShimEnv(t, nil)
	slave := e.useRealPTY(t)
	e.runc.holdOutput = true
	id := e.runDetached(t, CreateOptions{Terminal: true})

	first := e.attach(t, id)
	_, _ = first.keyboard.Write([]byte("typed\n"))
	if line := readLine(t, slave()); line != "typed\n" {
		t.Errorf("the container read %q", line)
	}
	if size := sizeOf(t, slave()); size != (TerminalSize{Cols: 100, Rows: 30}) { // 크기는 입력보다 먼저 보낸다
		t.Errorf("size = %v", size)
	}
	first.sizes <- TerminalSize{Cols: 120, Rows: 40}
	waitFor(t, "the new size", func() bool { return sizeOf(t, slave()) == TerminalSize{Cols: 120, Rows: 40} })
	waitFor(t, "the echo", func() bool { return first.stdout.String() == "typed\r\n" })

	first.leave()
	if result := first.wait(t); !result.Detached {
		t.Errorf("result = %+v, want detached", result)
	}
	e.assertStored(t, id, StateRunning)
	assertEvents(t, e) // 컨테이너에 신호를 보내지 않는다

	second := e.attach(t, id)
	waitFor(t, "the second user", func() bool { return sizeOf(t, slave()) == TerminalSize{Cols: 100, Rows: 30} })
	_ = e.runc.write(logs.Stdout, "bye\n")
	e.runc.closeOutput()
	e.shimReaper.release(6)
	if result := second.wait(t); result != (AttachResult{ExitCode: 6}) {
		t.Errorf("result = %+v, want exit code 6", result)
	}
	if got := second.stdout.String(); got != "bye\r\n" {
		t.Errorf("the second user saw %q", got)
	}
	if out, _ := e.readLogs(t, id); out != "typed\r\nbye\r\n" { // 붙은 사람이 있어도 로그는 그대로 남는다
		t.Errorf("logs = %q", out)
	}
}

// 가상 터미널이 없는 컨테이너에서는 출력만 출처별로 보인다. 입력은 읽지도 않는다.
func TestAttach_WithoutTerminal(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.holdOutput = true
	id := e.runDetached(t)
	_ = e.runc.write(logs.Stdout, "before attach\n")
	waitFor(t, "the log", func() bool { out, _ := e.readLogs(t, id); return out != "" })

	a := e.attach(t, id)
	go func() {
		if _, err := a.keyboard.Write([]byte("ignored\n")); err == nil { // 아무도 읽지 않으면 테스트가 끝나며 닫힐 때까지 반환하지 않는다
			t.Error("the input must not be read")
		}
	}()
	waitFor(t, "the output", func() bool {
		_ = e.runc.write(logs.Stdout, "out\n")
		return a.stdout.String() != ""
	})
	_ = e.runc.write(logs.Stderr, "err\n")
	e.runc.closeOutput()
	e.shimReaper.release(0)
	if result := a.wait(t); result != (AttachResult{}) {
		t.Errorf("result = %+v, want exit code 0", result)
	}
	if out, errOut := a.stdout.String(), a.stderr.String(); strings.Contains(out, "before") || errOut != "err\n" {
		t.Errorf("stdout = %q, stderr = %q", out, errOut)
	}
}

// attach가 반환했을 때는 shim이 할 일을 모두 마쳤다: 종료 코드가 기록되어 있고, --rm이면 컨테이너가 지워져 있다
func TestAttach_ReturnsAfterShimFinishes(t *testing.T) {
	for name, autoRemove := range map[string]bool{"keep": false, "auto remove": true} {
		t.Run(name, func(t *testing.T) {
			e := liveShimEnv(t, nil)
			e.runc.holdOutput = true
			id := e.runDetached(t, CreateOptions{AutoRemove: autoRemove})
			a := e.attach(t, id)
			waitFor(t, "the output", func() bool { _ = e.runc.write(logs.Stdout, "x"); return a.stdout.String() != "" })
			e.runc.closeOutput()
			e.shimReaper.release(9)
			if result := a.wait(t); result.ExitCode != 9 {
				t.Errorf("result = %+v, want exit code 9", result)
			}
			if autoRemove {
				e.assertNoTrace(t, id)
			} else {
				e.assertExitCode(t, id, 9)
			}
		})
	}
}

// runTalking : 테스트가 끝날 때까지 출력을 계속하는 백그라운드 컨테이너. 언제 붙어도 새로 나오는 출력이 있다.
func (e *testEnv) runTalking(t *testing.T) string {
	t.Helper()
	e.runc.holdOutput = true
	id := e.runDetached(t)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				_ = e.runc.write(logs.Stdout, "x")
			}
		}
	}()
	return id
}

// 반환한 뒤에는 출력을 쓰지 않는다. 호출자는 곧바로 터미널을 되돌리고 자기 메시지를 출력한다.
func TestAttach_WaitsForOutputInProgress(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runTalking(t)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	var written atomic.Bool
	slow := writerFunc(func(p []byte) (int, error) {
		leave() // 쓰는 도중에 분리 키를 누른다
		time.Sleep(100 * time.Millisecond)
		written.Store(true)
		return len(p), nil
	})
	if result, err := e.rt.Attach(ctx, e.find(t, id), AttachOptions{Stdout: slow, Stderr: slow}); err != nil || !result.Detached {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if !written.Load() {
		t.Fatal("attach returned while the output was being written")
	}
}

// 출력을 받던 쪽이 먼저 끝나면(`| head`) 빠져나온 것으로 본다
func TestAttach_ReaderGone(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runTalking(t)
	gone := writerFunc(func([]byte) (int, error) { return 0, syscall.EPIPE })
	result, err := e.rt.Attach(context.Background(), e.find(t, id), AttachOptions{Stdout: gone, Stderr: gone})
	if err != nil || !result.Detached {
		t.Fatalf("result = %+v, %v", result, err)
	}
	e.assertStored(t, id, StateRunning)
}

func TestAttach_Refused(t *testing.T) {
	ctx := context.Background()
	t.Run("not started", func(t *testing.T) {
		e := liveShimEnv(t, nil)
		meta, err := e.rt.Create(ctx, CreateOptions{Terminal: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.rt.Attach(ctx, meta, AttachOptions{}); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("err = %v, want ErrNotRunning", err)
		}
	})
	t.Run("ended", func(t *testing.T) {
		e := newTestEnv(t)
		id := e.runDetached(t)
		if _, err := e.rt.Attach(ctx, e.find(t, id), AttachOptions{}); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("err = %v, want ErrNotRunning", err)
		}
	})
	t.Run("no shim", func(t *testing.T) { // 포그라운드 run이거나 shim이 죽었다
		e := newTestEnv(t)
		e.runc.keepRunning = true
		id := e.runDetached(t)
		if _, err := e.rt.Attach(ctx, e.find(t, id), AttachOptions{}); !errors.Is(err, ErrNotAttachable) {
			t.Fatalf("err = %v, want ErrNotAttachable", err)
		}
	})
}

// 정확한 ID에만 붙는다. 사라진 컨테이너의 ID를 이름으로 쓰는 컨테이너나, 접두어와 이름이 같은 컨테이너에 대신 붙지 않는다.
func TestAttach_RequiresExactID(t *testing.T) {
	e := liveShimEnv(t, nil)
	const gone = "aabbccddeeff"
	id := e.runDetached(t, CreateOptions{ID: "aabbcc000000", Name: gone, Terminal: true})
	b := e.find(t, gone)
	if b.ID != id {
		t.Fatalf("get = %+v; other commands must still find the container by name", b)
	}

	for _, ref := range []string{gone, id[:6], ""} {
		// 생성 시각은 B의 것으로 맞춰서, 시각이 달라서가 아니라 ID가 달라서 거부되는지 본다
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		result, err := e.rt.Attach(ctx, &ContainerMetadata{ID: ref, CreatedAt: b.CreatedAt}, AttachOptions{Stdin: strings.NewReader("typed for another container\r"), Stdout: io.Discard, Stderr: io.Discard})
		cancel()
		if err == nil {
			t.Errorf("attach %q = %+v, want an error", ref, result)
		}
		if ref == gone && !errors.Is(err, store.ErrNotFound) {
			t.Errorf("attach %q: error = %v, want ErrNotFound", ref, err)
		}
	}
}

// afterFirstGet : 레코드를 처음 읽은 직후에 after를 부르는 저장소. 그때 끼어든 다른 gocker 프로세스를 흉내 낸다.
type afterFirstGet struct {
	store.ContainerStore
	after func()
}

func (s *afterFirstGet) Get(id string) (*ContainerMetadata, error) {
	meta, err := s.ContainerStore.Get(id)
	if f := s.after; f != nil {
		s.after = nil
		f()
	}
	return meta, err
}

// keyboard : 읽은 횟수를 세는 표준 입력
type keyboard struct {
	io.Reader
	reads atomic.Int32
}

func (k *keyboard) Read(p []byte) (int, error) {
	k.reads.Add(1)
	return k.Reader.Read(p)
}

// 찾아 둔 컨테이너 A가 사라지고 같은 전체 ID로 B가 만들어지면, 이름이 같든 다르든 B에 붙지 않고 표준 입력도 읽지 않는다.
// 레코드를 읽고 소켓에 접속하기 전에 바뀌는 경우도 마찬가지다.
func TestAttach_ReusedID(t *testing.T) {
	const id = "aabbcc001122"
	for _, when := range []string{"before attach", "before connecting"} {
		for _, name := range []string{"box", "other"} {
			t.Run(when+"/"+name, func(t *testing.T) {
				ctx := context.Background()
				e := liveShimEnv(t, nil)
				e.runDetached(t, CreateOptions{ID: id, Name: "box", Terminal: true})
				a := e.find(t, "box")

				var slave func() *os.File
				replace := func() {
					released := make(chan struct{})
					time.AfterFunc(20*time.Millisecond, func() { // runc delete -f로 죽은 프로세스
						e.shimReaper.release(137)
						close(released)
					})
					if err := e.rt.Delete(ctx, id, true); err != nil {
						t.Fatalf("delete A: %v", err)
					}
					if err := e.waitShim(t); err != nil {
						t.Fatalf("shim of A: %v", err)
					}
					<-released // 이제 B를 위해 reaper를 다시 준비해도 된다
					e.shimReaper.releaseOnce = sync.Once{}
					e.shimReaper.keepRunning()
					slave = e.useRealPTY(t)
					e.runc.holdOutput = true // B의 터미널은 B가 끝날 때까지 열려 있다
					e.runDetached(t, CreateOptions{ID: id, Name: name, Terminal: true})
				}
				if when == "before attach" {
					replace()
				} else {
					e.rt.(*runcRuntime).store = &afterFirstGet{e.store, replace}
				}

				stdin := &keyboard{Reader: strings.NewReader("typed for A\n")}
				wait, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				result, err := e.rt.Attach(wait, a, AttachOptions{Stdin: stdin, Stdout: io.Discard, Stderr: io.Discard})
				if !errors.Is(err, store.ErrNotFound) {
					t.Errorf("attach = %+v, %v; want ErrNotFound", result, err)
				}
				if n := stdin.reads.Load(); n != 0 {
					t.Errorf("stdin was read %d times", n)
				}

				// B는 그대로 실행 중이고, B를 찾아서 붙으면 그 입력이 첫 줄이다
				user := e.attach(t, id)
				go func() { _, _ = io.WriteString(user.keyboard, "typed for B\n") }()
				if line := readLine(t, slave()); line != "typed for B\n" {
					t.Errorf("B read %q first", line)
				}
			})
		}
	}
}

// otherGocker : 같은 저장소와 runc를 쓰는 다른 gocker 프로세스. 만든 컨테이너는 별도의 shim이 맡고, 끝나지 않고 계속 실행된다.
func (e *testEnv) otherGocker(t *testing.T) ContainerRuntime {
	t.Helper()
	rp := &fakeReaper{runc: e.runc}
	rp.keepRunning()
	shims := &fakeLauncher{
		rt:    NewContainerRuntime(e.bundle, nil, e.runc, e.store, rp, nil).(*runcRuntime),
		ctx:   context.Background(),
		alive: make(chan error, 1),
	}
	t.Cleanup(func() { // 임시 디렉터리가 지워지기 전에 shim이 마지막 기록을 마치게 한다
		e.runc.closeOutput()
		rp.release(0)
		shims.wg.Wait()
	})
	return NewContainerRuntime(e.bundle, nil, e.runc, e.store, rp, shims)
}

// replace : 컨테이너 id를 강제로 지우고, 그것을 맡은 프로세스가 할 일을 마치기 전에 같은 ID로 다른 컨테이너를 실행한다.
// 반환한 함수는 지우는 명령이 끝나기를 기다린 뒤, 새 컨테이너가 그대로 실행 중인지 확인한다.
func (e *testEnv) replace(t *testing.T, id string) (assertUntouched func()) {
	t.Helper()
	ctx := context.Background()
	deleted := make(chan error, 1)
	go func() { deleted <- e.rt.Delete(ctx, id, true) }() // 레코드까지 지우고, 맡은 프로세스를 기다린다
	waitFor(t, "the first container to be removed", func() bool { _, err := e.store.Get(id); return err != nil })
	if _, err := e.otherGocker(t).Run(ctx, RunOptions{Detach: true, CreateOptions: CreateOptions{ID: id, Name: "new"}}); err != nil {
		t.Fatalf("run the new container: %v", err)
	}

	return func() {
		t.Helper()
		if err := <-deleted; err != nil {
			t.Errorf("delete the first container: %v", err)
		}
		meta, err := e.store.Get(id)
		if err != nil {
			t.Fatalf("the new container was removed: %v", err)
		}
		if meta.Name != "new" || meta.State != StateRunning || meta.ExitCode != nil {
			t.Errorf("the new container = %s with exit code %v, want RUNNING", meta.State, meta.ExitCode)
		}
		if state, err := e.runc.State(ctx, id); err != nil || state.Status != runc.StatusRunning || !e.bundle.Exists(id) {
			t.Errorf("the new container is gone: runc=%+v, %v", state, err)
		}
		if _, err := os.Stat(e.layout.AttachSocketPath(id)); err != nil {
			t.Errorf("attach socket of the new container: %v", err)
		}
	}
}

// 컨테이너가 지워진 뒤 같은 ID로 다른 컨테이너가 만들어져도, 늦게 끝난 shim이나 포그라운드 run은 그것을 자기 컨테이너로 착각하지 않는다
func TestLateEndKeepsReusedID(t *testing.T) {
	for _, autoRemove := range []bool{false, true} {
		t.Run(fmt.Sprintf("shim/rm=%t", autoRemove), func(t *testing.T) {
			e := liveShimEnv(t, nil)
			id := e.runDetached(t, CreateOptions{AutoRemove: autoRemove})
			assertUntouched := e.replace(t, id)
			e.shimReaper.release(137) // 이제 첫 컨테이너의 종료를 알아챈다
			if err := e.waitShim(t); err != nil {
				t.Errorf("shim: %v", err)
			}
			assertUntouched()
		})
		t.Run(fmt.Sprintf("foreground/rm=%t", autoRemove), func(t *testing.T) {
			e := foregroundEnv(t, 0)
			id, wait := e.runForeground(t, RunOptions{CreateOptions: CreateOptions{AutoRemove: autoRemove}})
			assertUntouched := e.replace(t, id)
			e.reaper.release(137)
			if res, err := wait(); err != nil || res.ExitCode != 137 {
				t.Errorf("run = %+v, %v; want exit code 137", res, err)
			}
			assertUntouched()
		})
	}
}

// prepare : gocker가 shim을 띄우기 직전까지 만들어 둔 컨테이너 (레코드와 번들)
func (e *testEnv) prepare(t *testing.T, id string) {
	t.Helper()
	if err := e.store.Put(newMetadata(id, CreateOptions{}, e.layout.BundleDir(id))); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bundle.Create(context.Background(), id, nil); err != nil {
		t.Fatal(err)
	}
}

// 결과를 받을 gocker가 죽었으면 shim이 runc 컨테이너를 지운다. 이때도 그 사이에 같은 ID로 만든 다른 컨테이너는 지우지 않는다.
func TestShim_OrphanedShimKeepsReusedID(t *testing.T) {
	e := liveShimEnv(t, nil)
	const id = "aabbcc001122"
	e.prepare(t, id)

	var assertUntouched func()
	died := errors.New("broken pipe")
	err := e.shims.rt.Shim(context.Background(), id, func(result error) error {
		if result != nil {
			t.Fatalf("create: %v", result)
		}
		assertUntouched = e.replace(t, id)
		return died
	})
	if !errors.Is(err, died) {
		t.Errorf("shim error = %v, want the reason", err)
	}
	assertUntouched()
}

// 레코드가 이미 지워졌으면(runc 컨테이너가 생기기 전에 rm이 끝남) 남은 runc 컨테이너를 찾을 방법이 없으므로 shim이 지운다
func TestShim_OrphanedShimRemovesUnrecordedContainer(t *testing.T) {
	e := liveShimEnv(t, nil)
	const id = "aabbcc001122"
	e.prepare(t, id)
	died := errors.New("broken pipe")
	err := e.shims.rt.Shim(context.Background(), id, func(error) error {
		if err := errors.Join(e.bundle.Delete(id), e.store.Delete(id)); err != nil {
			t.Fatal(err)
		}
		return died
	})
	if !errors.Is(err, died) {
		t.Errorf("shim error = %v, want the reason", err)
	}
	if len(e.runc.deleted) != 1 || e.runc.deleted[0] != id {
		t.Errorf("deleted = %v, want the unrecorded runc container", e.runc.deleted)
	}
	e.assertNoTrace(t, id)
}

// 붙을 소켓을 만들 수 없으면 컨테이너를 만들지 않는다
func TestShim_AttachSocketFailureFailsCreate(t *testing.T) {
	e := liveShimEnv(t, nil)
	const id = "abcdef012345"
	blocked := unpackFunc(func(string) error { return os.Mkdir(e.layout.AttachSocketPath(id), 0755) })
	if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id, RootFS: blocked}); !errors.Is(err, unix.EADDRINUSE) {
		t.Fatalf("create error = %v, want the reason the socket cannot be made", err)
	}
	e.assertNoTrace(t, id)
}
