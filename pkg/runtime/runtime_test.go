package runtime

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/attach"
	"github.com/oyt2020/gocker/pkg/bundle"
	"github.com/oyt2020/gocker/pkg/logs"
	"github.com/oyt2020/gocker/pkg/oci"
	"github.com/oyt2020/gocker/pkg/reaper"
	"github.com/oyt2020/gocker/pkg/runc"
	"github.com/oyt2020/gocker/pkg/shim"
	"github.com/oyt2020/gocker/pkg/store"
)

// fakeConsole : 실제 소켓 없이 PTY master 역할의 파이프를 넘겨주는 runc.Console
type fakeConsole struct {
	mu      sync.Mutex
	master  *os.File // 아직 넘겨주지 않은 master (파이프의 읽기 쪽)
	slave   *os.File // 컨테이너 쪽 (파이프의 쓰기 쪽)
	closed  int
	waitErr error
}

func (c *fakeConsole) Path() string { return "/fake/console.sock" }

func (c *fakeConsole) WaitMaster(ctx context.Context) (*os.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waitErr != nil {
		return nil, c.waitErr
	}
	if c.master == nil {
		return nil, errors.New("no master")
	}
	m := c.master
	c.master = nil
	return m, nil
}

func (c *fakeConsole) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed++
	if c.master != nil {
		_ = c.master.Close()
		c.master = nil
	}
	return nil
}

// fakeRunc : runc 바이너리 없이 상태만 흉내 내는 runc.RuncClient
type fakeRunc struct {
	mu        sync.Mutex
	status    map[string]string
	createErr error
	startErr  error
	waitErr   error  // Console.WaitMaster가 반환할 에러
	output    string // start 시 컨테이너가 쓰는 출력
	console   *fakeConsole
	deleted   []string
	onCreate  func()                          // Create 진입 시 호출 (호출 순서 검증용)
	onStart   func()                          // Start 진입 시 호출
	newPTY    func() (master, slave *os.File) // 가상 터미널로 파이프 대신 쓸 것 (useRealPTY 참고)

	keepRunning   bool            // true면 start 후 종료하지 않고 running 상태로 남는다
	ignoreSignals map[string]bool // 받아도 종료하지 않는 신호
	signals       []string        // Kill로 전달된 신호 (순서대로)
	killErr       error
	stateErr      error
	deleteErr     error

	createStdin io.Reader  // 마지막 Create에 전달된 표준 입력
	stdio       []*os.File // 컨테이너가 물려받은 표준 출력과 표준 에러 (가상 터미널이 없을 때)
	holdOutput  bool       // true면 start 후에도 출력을 닫지 않는다. 테스트가 write로 출력하고 closeOutput으로 닫는다

	lastID    string              // 마지막으로 만든 컨테이너
	events    []string            // 컨테이너가 겪은 일의 순서: "kill:SIGTERM"(runc kill), "signal:SIGTERM"(부모가 직접 보낸 신호), "delete"
	onStopped func(signal string) // 신호로 컨테이너가 종료될 때 호출 (잠금 밖에서)
}

func (f *fakeRunc) eventLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// dupFile : 프로세스가 파일을 물려받은 것처럼 복제한다. 원본을 닫아도 살아 있다.
func dupFile(f *os.File) *os.File {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		panic(err)
	}
	return os.NewFile(uintptr(fd), f.Name())
}

// write : 컨테이너가 출력한다. 가상 터미널이 있으면 어느 출처든 터미널로 나온다.
func (f *fakeRunc) write(stream logs.Stream, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writeLocked(stream, text)
}

func (f *fakeRunc) writeLocked(stream logs.Stream, text string) (err error) {
	switch {
	case f.console != nil:
		_, err = f.console.slave.WriteString(text)
	case len(f.stdio) == 2 && stream == logs.Stderr:
		_, err = f.stdio[1].WriteString(text)
	case len(f.stdio) > 0:
		_, err = f.stdio[0].WriteString(text)
	}
	return err
}

// closeOutput : 컨테이너의 프로세스가 모두 끝나 커널이 출력을 닫는다
func (f *fakeRunc) closeOutput() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeOutputLocked()
}

func (f *fakeRunc) closeOutputLocked() {
	if f.console != nil && f.console.slave != nil {
		_ = f.console.slave.Close()
	}
	for _, file := range f.stdio {
		_ = file.Close()
	}
}

func (f *fakeRunc) setDeleteErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteErr = err
}

func (f *fakeRunc) sentSignals() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.signals...)
}

// fakeInitPid : fakeRunc.Create가 pid 파일에 기록하는 컨테이너 init PID
const fakeInitPid = 4242

// fakeReaper : 실제 프로세스 없이 종료 코드를 돌려주는 reaper.Reaper
type fakeReaper struct {
	mu       sync.Mutex
	adopted  int
	waited   []int // Wait가 호출된 pid
	exitCode int
	waitErr  error

	runc *fakeRunc // signal로 보낸 신호를 받을 컨테이너

	// running이 nil이 아니면 Wait는 release로 닫힐 때까지 반환하지 않는다 (실행 중인 컨테이너를 흉내)
	running     chan struct{}
	releaseOnce sync.Once
}

// keepRunning : 이후의 Wait가 release 될 때까지 기다리게 한다
func (f *fakeReaper) keepRunning() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = make(chan struct{})
}

// release : 컨테이너 프로세스가 exitCode로 종료한 상황을 만든다
func (f *fakeReaper) release(exitCode int) {
	f.releaseOnce.Do(func() {
		f.mu.Lock()
		f.exitCode = exitCode
		running := f.running
		f.mu.Unlock()
		if running != nil {
			close(running)
		}
	})
}

func (f *fakeReaper) Adopt() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adopted++
	return nil
}

func (f *fakeReaper) Child(pid int) (reaper.Child, error) { return fakeChild{f, pid}, nil }

// fakeChild : fakeReaper가 맡은 컨테이너의 init 프로세스
type fakeChild struct {
	reaper *fakeReaper
	pid    int
}

func (c fakeChild) Wait(ctx context.Context) (int, error) { return c.reaper.wait(ctx, c.pid) }
func (c fakeChild) Signal(sig syscall.Signal) error       { return c.reaper.signal(c.pid, sig) }

func (f *fakeReaper) wait(ctx context.Context, pid int) (int, error) {
	f.mu.Lock()
	f.waited = append(f.waited, pid)
	running := f.running
	f.mu.Unlock()

	if running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waitErr != nil {
		return -1, f.waitErr
	}
	return f.exitCode, nil
}

func (f *fakeReaper) signal(pid int, sig syscall.Signal) error {
	if pid != fakeInitPid {
		return fmt.Errorf("signal sent to pid %d, want the container init %d", pid, fakeInitPid)
	}
	f.runc.mu.Lock()
	id := f.runc.lastID
	f.runc.mu.Unlock()
	f.runc.deliver(id, "signal", unix.SignalName(sig))
	return nil
}

func (f *fakeReaper) adoptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.adopted
}

func newFakeRunc() *fakeRunc {
	return &fakeRunc{status: map[string]string{}}
}

func (f *fakeRunc) NewConsole() (runc.Console, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.console = &fakeConsole{waitErr: f.waitErr}
	return f.console, nil
}

func (f *fakeRunc) Create(ctx context.Context, id, bundleDir, pidFile string, ioOpts *runc.IOOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onCreate != nil {
		f.onCreate()
	}
	f.createStdin, f.stdio = nil, nil
	if ioOpts != nil {
		f.createStdin = ioOpts.Stdin
		for _, w := range []io.Writer{ioOpts.Stdout, ioOpts.Stderr} {
			if file, ok := w.(*os.File); ok {
				f.stdio = append(f.stdio, dupFile(file))
			}
		}
	}
	if f.createErr != nil {
		return f.createErr // 도중에 중단된 runc처럼, 자식이 출력을 쥔 채 남아 있다
	}
	// 실제 runc create처럼 컨테이너 init PID를 pid 파일에 기록한다
	if pidFile != "" {
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(fakeInitPid)), 0644); err != nil {
			return err
		}
	}
	if ioOpts != nil && ioOpts.ConsoleSocket != "" {
		master, slave, err := os.Pipe()
		if err != nil {
			return err
		}
		if f.newPTY != nil {
			master, slave = f.newPTY()
		}
		f.console.mu.Lock()
		f.console.master, f.console.slave = master, slave
		f.console.mu.Unlock()
	} else {
		f.console = nil
	}
	f.status[id] = runc.StatusCreated
	f.lastID = id
	return nil
}

func (f *fakeRunc) Start(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	if f.onStart != nil {
		f.onStart()
	}
	// 컨테이너가 출력을 쓰고 곧바로 종료한 상황: 컨테이너 쪽이 닫혀 읽는 쪽도 끝난다
	if f.output != "" {
		_ = f.writeLocked(logs.Stdout, f.output)
	}
	if !f.holdOutput {
		f.closeOutputLocked()
	}
	if f.keepRunning {
		f.status[id] = runc.StatusRunning
	} else {
		f.status[id] = runc.StatusStopped
	}
	return nil
}

// Kill / State : 실제 클라이언트처럼 ctx가 끝났으면 ctx 에러를, 컨테이너가 없으면 runc.ErrNotFound를 감싸 반환한다
func (f *fakeRunc) Kill(ctx context.Context, id, signal string) error {
	f.mu.Lock()
	if err := ctx.Err(); err != nil {
		f.mu.Unlock()
		return fmt.Errorf("runc kill interrupted: %w", err)
	}
	if f.killErr != nil {
		f.mu.Unlock()
		return f.killErr
	}
	if _, ok := f.status[id]; !ok {
		f.mu.Unlock()
		return fmt.Errorf("container %q: %w", id, runc.ErrNotFound)
	}
	f.mu.Unlock()
	f.deliver(id, "kill", signal)
	return nil
}

// deliver : 컨테이너 프로세스에 신호가 도착한 상황. via는 보낸 방법이다 (events 참고).
func (f *fakeRunc) deliver(id, via, signal string) {
	f.mu.Lock()
	f.signals = append(f.signals, signal)
	f.events = append(f.events, via+":"+signal)
	stopped := !f.ignoreSignals[signal]
	if stopped {
		f.status[id] = runc.StatusStopped
		f.closeOutputLocked()
	}
	onStopped := f.onStopped
	f.mu.Unlock()

	if stopped && onStopped != nil {
		onStopped(signal)
	}
}

func (f *fakeRunc) Delete(ctx context.Context, id string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.status[id]; !ok {
		return fmt.Errorf("container %q: %w", id, runc.ErrNotFound)
	}
	delete(f.status, id)
	f.closeOutputLocked()
	f.deleted = append(f.deleted, id)
	f.events = append(f.events, "delete")
	return nil
}

func (f *fakeRunc) State(ctx context.Context, id string) (*runc.RuncState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("runc state interrupted: %w", err)
	}
	if f.stateErr != nil {
		return nil, f.stateErr
	}
	s, ok := f.status[id]
	if !ok {
		return nil, fmt.Errorf("container %q: %w", id, runc.ErrNotFound)
	}
	return &runc.RuncState{ID: id, Status: s}, nil
}

func (f *fakeRunc) Run(ctx context.Context, id, bundleDir, pidFile string, ioOpts *runc.IOOption) error {
	return nil
}

// fakeLauncher : 별도 프로세스 대신 같은 프로세스 안에서 shim을 실행하는 shim.Launcher.
//
// 기본은 컨테이너를 만드는 단계만 실행한다. 그 뒤의 일을 하지 않으므로 컨테이너를 만든 직후 강제로 죽은 shim과 같고,
// 종료 코드와 무관한 테스트가 shim이 레코드를 쓰는 시점을 신경 쓰지 않아도 된다.
// alive를 만들어 두면 실제 shim처럼 컨테이너가 끝날 때까지 남아 종료 코드를 기록한다.
type fakeLauncher struct {
	rt    *runcRuntime    // shim 프로세스 쪽의 런타임. gocker 쪽과 저장소와 runc는 같고 reaper가 다르다.
	alive chan error      // Shim이 반환한 값이 들어온다
	ctx   context.Context // 취소하면 shim이 SIGTERM을 받은 것과 같다
	wg    sync.WaitGroup  // 실행 중인 Shim
}

func (f *fakeLauncher) Launch(ctx context.Context, id, logPath string) error {
	if f.alive == nil {
		users, err := attach.Listen(f.rt.bundleMgr.Layout().AttachSocketPath(id))
		if err != nil {
			return err
		}
		defer users.Close()
		_, proc, err := f.rt.shimCreate(ctx, id, users)
		for _, output := range proc.outputs {
			_ = output.src.Close() // 프로세스가 죽으면 커널이 닫는다
		}
		return err
	}
	ready := make(chan error, 1)
	f.wg.Go(func() {
		f.alive <- f.rt.Shim(f.ctx, id, func(result error) error {
			ready <- result
			return nil
		})
	})
	return <-ready
}

type testEnv struct {
	rt         ContainerRuntime
	runc       *fakeRunc
	reaper     *fakeReaper // gocker 쪽
	shims      *fakeLauncher
	shimReaper *fakeReaper // shim 쪽
	bundle     bundle.BundleManager
	store      store.ContainerStore
	layout     *bundle.Layout
}

// newLayout : 임시 디렉터리에 두는 저장소. 유닉스 소켓의 경로는 107바이트까지라 테스트 이름이 들어가는 t.TempDir은 너무 길 수 있다.
func newLayout(t *testing.T) *bundle.Layout {
	t.Helper()
	dir, err := os.MkdirTemp("", "gocker")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return bundle.NewLayout(dir)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	layout := newLayout(t)
	bm := bundle.NewBundleManager(layout)
	st := store.NewFileStore(layout.StateDir())
	fr := newFakeRunc()
	rp, shimRp := &fakeReaper{runc: fr}, &fakeReaper{runc: fr}
	shims := &fakeLauncher{
		rt:  NewContainerRuntime(bm, nil, fr, st, shimRp, nil).(*runcRuntime),
		ctx: context.Background(),
	}
	return &testEnv{
		rt:         NewContainerRuntime(bm, nil, fr, st, rp, shims),
		runc:       fr,
		reaper:     rp,
		shims:      shims,
		shimReaper: shimRp,
		bundle:     bm,
		store:      st,
		layout:     layout,
	}
}

// assertNoTrace : 컨테이너의 레코드, 잠금 파일, 번들이 하나도 남지 않았는지 확인
func (e *testEnv) assertNoTrace(t *testing.T, id string) {
	t.Helper()
	if _, err := e.store.Get(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("record for %s should be gone, got err=%v", id, err)
	}
	if e.bundle.Exists(id) {
		t.Fatalf("bundle for %s should be gone", id)
	}
	entries, err := os.ReadDir(e.layout.StateDir())
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read state dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("state dir should be empty, got %d entries (first: %s)", len(entries), entries[0].Name())
	}
}

func TestCreate_RecordIsSourceOfTruth(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	meta, err := e.rt.Create(ctx, CreateOptions{Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if meta.ID == "" || meta.State != StateCreated {
		t.Fatalf("unexpected metadata: %+v", meta)
	}

	stored, err := e.store.Get(meta.ID)
	if err != nil {
		t.Fatalf("record not stored: %v", err)
	}
	if stored.BundlePath != e.layout.BundleDir(meta.ID) || !e.bundle.Exists(meta.ID) {
		t.Fatalf("bundle not created at recorded path %q", stored.BundlePath)
	}

	// 메타데이터는 번들 디렉터리 밖(state 디렉터리)에 있어야 한다
	entries, _ := os.ReadDir(e.layout.BundleDir(meta.ID))
	for _, entry := range entries {
		if entry.Name() == "metadata.json" || entry.Name() == ".lock" {
			t.Fatalf("metadata must not live in the bundle dir: %s", entry.Name())
		}
	}

	list, err := e.rt.List(ctx, true)
	if err != nil || len(list) != 1 || list[0].ID != meta.ID {
		t.Fatalf("list: %+v, %v", list, err)
	}
	if running, _ := e.rt.List(ctx, false); len(running) != 0 {
		t.Fatalf("created container must not be listed as running: %+v", running)
	}
}

func TestCreate_DuplicateID(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const id = "abcdef012345"

	if _, err := e.rt.Create(ctx, CreateOptions{ID: id}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := e.rt.Create(ctx, CreateOptions{ID: id}); err == nil {
		t.Fatalf("expected error for duplicate id")
	}
	// 실패한 두 번째 생성이 기존 컨테이너를 롤백으로 지워서는 안 된다
	if _, err := e.store.Get(id); err != nil || !e.bundle.Exists(id) {
		t.Fatalf("existing container damaged by failed duplicate create: %v", err)
	}
}

func TestCreate_RollbackLeavesNoTrace(t *testing.T) {
	e := newTestEnv(t)
	e.runc.createErr = errors.New("boom")
	const id = "abcdef012345"

	if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id, Terminal: true}); err == nil {
		t.Fatalf("expected create error")
	}
	e.assertNoTrace(t, id)
	if e.runc.console.closed == 0 {
		t.Fatalf("console must be closed on failure")
	}
}

func TestCreate_MasterReceiveFailureRollsBackRuncContainer(t *testing.T) {
	e := newTestEnv(t)
	e.runc.waitErr = errors.New("timeout waiting for pty master")
	const id = "abcdef012345"

	if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id, Terminal: true}); err == nil {
		t.Fatalf("expected create error")
	}
	e.assertNoTrace(t, id)
	if len(e.runc.deleted) != 1 || e.runc.deleted[0] != id {
		t.Fatalf("runc container must be deleted on rollback, deleted=%v", e.runc.deleted)
	}
	// 아무도 가져가지 않은 master는 Console.Close가 회수한다
	if _, err := e.runc.console.slave.Write([]byte("x")); err == nil {
		t.Fatalf("untaken pty master leaked")
	}
}

func TestRun_TerminalCopiesOutputAndRemoves(t *testing.T) {
	e := newTestEnv(t)
	e.runc.output = "hello from pty\r\n"

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := e.rt.Run(ctx, RunOptions{
		CreateOptions: CreateOptions{Terminal: true, AutoRemove: true},
		Stdout:        &out,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ID == "" {
		t.Fatalf("run must report the container id")
	}
	// Run이 반환된 시점에는 출력 고루틴이 끝나 있으므로 버퍼를 바로 읽어도 된다
	if out.String() != e.runc.output {
		t.Fatalf("output = %q, want %q", out.String(), e.runc.output)
	}
	e.assertNoTrace(t, res.ID)
}

// 포그라운드 run: runc create 이전에 subreaper가 되고, 컨테이너 init을 wait하여 종료 코드를 반환/기록한다
func TestRun_ForegroundReturnsAndRecordsExitCode(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.exitCode = 7

	adoptedBeforeCreate := -1
	e.runc.onCreate = func() { adoptedBeforeCreate = e.reaper.adoptCount() }

	res, err := e.rt.Run(context.Background(), RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", res.ExitCode)
	}
	if adoptedBeforeCreate != 1 {
		t.Fatalf("Adopt must be called before runc create (adopt count at create = %d)", adoptedBeforeCreate)
	}
	if len(e.reaper.waited) != 1 || e.reaper.waited[0] != fakeInitPid {
		t.Fatalf("must wait on the container init pid %d, waited=%v", fakeInitPid, e.reaper.waited)
	}

	stored, err := e.store.Get(res.ID)
	if err != nil {
		t.Fatalf("record missing: %v", err)
	}
	if stored.State != StateStopped || stored.Pid != 0 {
		t.Fatalf("exited container must be STOPPED without pid: %+v", stored)
	}
	if stored.ExitCode == nil || *stored.ExitCode != 7 {
		t.Fatalf("exit code must be recorded, got %v", stored.ExitCode)
	}
	if stored.StartedAt.IsZero() || stored.FinishedAt.Before(stored.StartedAt) {
		t.Fatalf("start and finish times must be recorded in order: %s, %s", stored.StartedAt, stored.FinishedAt)
	}
	if e.shimReaper.adoptCount() != 0 {
		t.Fatalf("foreground run must not use a shim")
	}
}

func TestRun_TerminalReturnsExitCode(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.exitCode = 130

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := e.rt.Run(ctx, RunOptions{CreateOptions: CreateOptions{Terminal: true, AutoRemove: true}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 130 {
		t.Fatalf("exit code = %d, want 130", res.ExitCode)
	}
	if e.reaper.adoptCount() != 1 {
		t.Fatalf("terminal run must adopt the container process")
	}
	e.assertNoTrace(t, res.ID) // --rm: 종료 코드 기록 후 삭제까지 완료
}

// detach: gocker는 입양도 wait도 하지 않고 바로 반환한다. 그 일은 shim이 맡는다.
func TestRun_DetachDoesNotWait(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.exitCode = 7

	res, err := e.rt.Run(context.Background(), RunOptions{Detach: true})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("detached run must report 0, got %d", res.ExitCode)
	}
	if e.reaper.adoptCount() != 0 || len(e.reaper.waited) != 0 {
		t.Fatalf("detached run must not adopt/wait (adopted=%d, waited=%v)", e.reaper.adoptCount(), e.reaper.waited)
	}
	if e.shimReaper.adoptCount() != 1 {
		t.Fatalf("the shim must adopt the container, adopted=%d", e.shimReaper.adoptCount())
	}
	e.assertStored(t, res.ID, StateRunning)
}

// cancelEnv : 포그라운드 run이 취소되는 상황을 위한 환경. 컨테이너는 실행 중으로 남고(Wait가 반환하지 않음),
// 신호로 종료되면 exitCodes에 정한 종료 코드로 Wait가 풀린다. 반환한 ctx는 delay 뒤에 취소된다.
func cancelEnv(t *testing.T, delay time.Duration, exitCodes map[string]int) (*testEnv, context.Context) {
	t.Helper()
	e := newTestEnv(t)
	impl := e.rt.(*runcRuntime)
	impl.cancelStopTimeout = 50 * time.Millisecond
	impl.killWaitTimeout = 100 * time.Millisecond

	e.runc.keepRunning = true
	e.reaper.keepRunning()
	e.runc.onStopped = func(signal string) { e.reaper.release(exitCodes[signal]) }
	t.Cleanup(func() { e.reaper.release(0) }) // 끝까지 종료되지 않는 시나리오의 대기 고루틴 정리

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	time.AfterFunc(delay, cancel)
	return e, ctx
}

func assertEvents(t *testing.T, e *testEnv, want ...string) {
	t.Helper()
	got := e.runc.eventLog()
	if len(got) != len(want) {
		t.Fatalf("runc calls = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("runc calls = %v, want %v", got, want)
		}
	}
}

// 포그라운드 run 중 취소(SIGINT / SIGTERM 수신): 컨테이너에 SIGTERM을 (runc를 거치지 않고) 직접 보내 정리할 기회를 주고,
// 끝날 때까지 기다려 실제 종료 코드를 반환/기록한다. 취소 자체는 에러가 아니다.
func TestRun_CancelStopsContainerGracefully(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, map[string]int{"SIGTERM": 7})

	res, err := e.rt.Run(ctx, RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit code = %d, want the container's exit code 7", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGTERM")

	stored, err := e.store.Get(res.ID)
	if err != nil {
		t.Fatalf("record missing: %v", err)
	}
	if stored.State != StateStopped || stored.ExitCode == nil || *stored.ExitCode != 7 {
		t.Fatalf("container must be recorded as STOPPED with exit code 7: %+v", stored)
	}
}

// SIGTERM을 무시하는 컨테이너: 유예 시간 뒤 SIGKILL로 끝내고 137을 반환한다
func TestRun_CancelEscalatesToSigkill(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, map[string]int{"SIGKILL": 137})
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true}

	res, err := e.rt.Run(ctx, RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 137 {
		t.Fatalf("exit code = %d, want 137", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGTERM", "signal:SIGKILL")
	e.assertStored(t, res.ID, StateStopped)
}

// --rm: 강제 삭제로 곧바로 죽이지 않고, 먼저 SIGTERM으로 끝낸 다음 삭제한다
func TestRun_CancelWithRemoveStopsBeforeDelete(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, map[string]int{"SIGTERM": 7})

	res, err := e.rt.Run(ctx, RunOptions{CreateOptions: CreateOptions{AutoRemove: true}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGTERM", "delete")
	e.assertNoTrace(t, res.ID)
}

// 가상 터미널 모드에서도 같다
func TestRun_TerminalCancelStopsContainer(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, map[string]int{"SIGTERM": 7})

	res, err := e.rt.Run(ctx, RunOptions{CreateOptions: CreateOptions{Terminal: true}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGTERM")
	e.assertStored(t, res.ID, StateStopped)
}

// SIGKILL 이후에도 끝나지 않으면 무한정 기다리지 않고 에러로 보고한다 (STOPPED로 기록하지 않는다)
func TestRun_CancelStillRunningAfterSigkillIsError(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, nil)
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true, "SIGKILL": true}

	begin := time.Now()
	res, err := e.rt.Run(ctx, RunOptions{})
	if err == nil {
		t.Fatalf("expected error when the container survives SIGKILL")
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("run did not give up promptly (took %s)", elapsed)
	}
	if res.ExitCode != -1 {
		t.Fatalf("exit code = %d, want -1", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGTERM", "signal:SIGKILL")
	e.assertStored(t, res.ID, StateRunning)
}

// signalRecorder : 받은 신호를 기록하기만 하는 프로세스
type signalRecorder struct {
	reaper.Child
	signals  []syscall.Signal
	onSignal func()
}

func (c *signalRecorder) Signal(sig syscall.Signal) error {
	c.signals = append(c.signals, sig)
	if c.onSignal != nil {
		c.onSignal()
	}
	return nil
}

// 취소와 컨테이너의 종료가 겹치면, 이미 수거한 프로세스에는 신호를 보내지 않고 원래 종료 결과를 반환한다
func TestTerminate_AfterReap(t *testing.T) {
	want := containerExit{code: 3, at: time.Now()}

	t.Run("before the first signal", func(t *testing.T) {
		e := newTestEnv(t)
		child := &signalRecorder{}
		exited := make(chan containerExit, 1)
		exited <- want
		exit := e.rt.(*runcRuntime).terminate("aabbccddeeff", child, exited, time.Second)
		if exit != want || len(child.signals) != 0 {
			t.Fatalf("exit=%+v signals=%v, want %+v without any signal", exit, child.signals, want)
		}
	})

	// 유예 시간이 다 된 순간에 이미 끝나 있으면 SIGKILL을 보내지 않는다. select는 준비된 것 중 하나를 무작위로 고르므로 여러 번 확인한다.
	t.Run("as the grace period ends", func(t *testing.T) {
		e := newTestEnv(t)
		for range 50 {
			exited := make(chan containerExit, 2) // 신호를 한 번 더 보내도 멈추지 않고 실패하도록 여유를 둔다
			child := &signalRecorder{onSignal: func() { exited <- want }}
			exit := e.rt.(*runcRuntime).terminate("aabbccddeeff", child, exited, 0)
			if exit != want || len(child.signals) != 1 || child.signals[0] != syscall.SIGTERM {
				t.Fatalf("exit=%+v signals=%v, want %+v after only SIGTERM", exit, child.signals, want)
			}
		}
	})
}

// 취소되지 않으면 신호를 보내지 않는다 (스스로 끝난 컨테이너의 종료 코드를 그대로 반환)
func TestRun_NoCancelSendsNoSignal(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.exitCode = 5

	res, err := e.rt.Run(context.Background(), RunOptions{})
	if err != nil || res.ExitCode != 5 {
		t.Fatalf("run = %+v, %v; want exit code 5", res, err)
	}
	assertEvents(t, e)
}

// 포그라운드 + 가상 터미널 X: 지정한 표준 입력 파일이 그대로 runc create에 전달된다
func TestRun_ForegroundConnectsStdin(t *testing.T) {
	e := newTestEnv(t)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()

	if _, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{AutoRemove: true}, Stdin: pr}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.runc.createStdin != io.Reader(pr) {
		t.Fatalf("runc create stdin = %v, want the given file", e.runc.createStdin)
	}
}

// 표준 입력을 지정하지 않으면 runc에 아무것도 넘기지 않는다 (nil 포인터가 든 인터페이스도 안 된다)
func TestRun_ForegroundWithoutStdinPassesNone(t *testing.T) {
	e := newTestEnv(t)

	if _, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{AutoRemove: true}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.runc.createStdin != nil {
		t.Fatalf("runc create stdin = %#v, want nil", e.runc.createStdin)
	}
}

// detach: 표준 입력을 지정해도 연결하지 않는다
func TestRun_DetachIgnoresStdin(t *testing.T) {
	e := newTestEnv(t)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()

	if _, err := e.rt.Run(context.Background(), RunOptions{Stdin: pr, Detach: true}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.runc.createStdin != nil {
		t.Fatalf("detached run must not connect stdin, got %#v", e.runc.createStdin)
	}
}

// 가상 터미널 없이 파일이 아닌 입력은 거부한다 (runc create가 입력이 끝날 때까지 반환하지 않게 되므로)
func TestRun_NonFileStdinIsRejected(t *testing.T) {
	e := newTestEnv(t)

	_, err := e.rt.Run(context.Background(), RunOptions{Stdin: strings.NewReader("data")})
	if !errors.Is(err, ErrStdinNotFile) {
		t.Fatalf("run error = %v, want ErrStdinNotFile", err)
	}
	if list, _ := e.store.List(); len(list) != 0 {
		t.Fatalf("rejected run must not create a container: %+v", list)
	}
}

// 가상 터미널이 없어도 파일이 아닌 곳으로 출력을 받을 수 있다. 반환한 시점에는 모두 옮겨져 있다.
func TestRun_ForegroundCopiesOutputToWriter(t *testing.T) {
	e := newTestEnv(t)
	e.runc.output = "hello\n"

	var out bytes.Buffer
	if _, err := e.rt.Run(context.Background(), RunOptions{Stdout: &out}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.String() != "hello\n" {
		t.Fatalf("output = %q", out.String())
	}
}

// 종료 코드를 얻지 못하면 0으로 뭉개지 않고 에러로 드러낸다
func TestRun_WaitFailureIsReported(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.waitErr = errors.New("no child processes")

	res, err := e.rt.Run(context.Background(), RunOptions{})
	if err == nil {
		t.Fatalf("expected wait error")
	}
	if res.ExitCode != -1 {
		t.Fatalf("exit code = %d, want -1 on wait failure", res.ExitCode)
	}
}

// exitHook : 종료 코드가 기록되는 순간을 알려 주는 저장소
type exitHook struct {
	store.ContainerStore
	onExit func()
}

func (h exitHook) Put(meta *ContainerMetadata) error {
	if meta.ExitCode != nil {
		h.onExit()
	}
	return h.ContainerStore.Put(meta)
}

// writerFunc : 함수를 io.Writer로 쓴다
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// 출력을 받는 쪽이 멈춰 있어도(예: 넘기지 않은 less) 종료 코드는 곧바로 기록된다
func TestRun_TerminalRecordsExitWithoutWaitingForOutput(t *testing.T) {
	e := newTestEnv(t)
	e.runc.output = "hello from pty\r\n"
	e.reaper.exitCode = 7

	recorded := make(chan struct{})
	e.rt.(*runcRuntime).store = exitHook{e.store, func() { close(recorded) }}
	stuck := writerFunc(func(p []byte) (int, error) {
		select {
		case <-recorded:
		case <-time.After(5 * time.Second):
			return 0, errors.New("the exit code was not recorded while the output was blocked")
		}
		return len(p), nil
	})

	res, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{Terminal: true}, Stdout: stuck})
	if err != nil || res.ExitCode != 7 {
		t.Fatalf("run = %+v, %v; want exit code 7", res, err)
	}
}

func TestRun_TerminalStartFailureCleansUp(t *testing.T) {
	e := newTestEnv(t)
	e.runc.startErr = errors.New("start failed")

	done := make(chan struct{})
	var res RunResult
	var err error
	go func() {
		// 컨테이너 쪽(slave)이 열린 채로 남아 있어도 출력 고루틴을 멈추고 반환해야 한다
		res, err = e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{Terminal: true}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Run blocked after start failure")
	}
	defer e.runc.console.slave.Close()

	if err == nil {
		t.Fatalf("expected start error")
	}
	e.assertNoTrace(t, res.ID)
	if len(e.runc.deleted) != 1 {
		t.Fatalf("runc container must be deleted, deleted=%v", e.runc.deleted)
	}
}

func TestStartStopTransitions(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	meta, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.rt.Start(ctx, meta.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if stored, _ := e.store.Get(meta.ID); stored.State != StateRunning {
		t.Fatalf("stored state = %s, want RUNNING", stored.State)
	}
	// fakeRunc는 start 직후 종료하므로 관측 상태는 STOPPED, 그 상태에서의 재시작은 거부된다
	if err := e.rt.Start(ctx, meta.ID); err == nil {
		t.Fatalf("expected error starting a stopped container")
	}
}

// startRunning : 실행 중으로 남는 컨테이너를 만들고, stop의 폴링/대기 시간을 테스트용으로 줄인다
func (e *testEnv) startRunning(t *testing.T) string {
	t.Helper()
	impl := e.rt.(*runcRuntime)
	impl.stopPollInterval = 5 * time.Millisecond
	impl.killWaitTimeout = 100 * time.Millisecond
	e.runc.keepRunning = true

	ctx := context.Background()
	meta, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.rt.Start(ctx, meta.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	return meta.ID
}

func (e *testEnv) assertStored(t *testing.T, id string, want ContainerState) {
	t.Helper()
	stored, err := e.store.Get(id)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if stored.State != want {
		t.Fatalf("stored state = %s, want %s", stored.State, want)
	}
}

func (e *testEnv) assertSignals(t *testing.T, want ...string) {
	t.Helper()
	got := e.runc.sentSignals()
	if len(got) != len(want) {
		t.Fatalf("signals = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("signals = %v, want %v", got, want)
		}
	}
}

func TestStop_SigtermStopsContainer(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertSignals(t, "SIGTERM")
	e.assertStored(t, id, StateStopped)
}

// SIGTERM을 무시하는 컨테이너: timeout 뒤 SIGKILL을 보내고, 종료를 확인한 다음에만 STOPPED를 기록한다
func TestStop_EscalatesToSigkillAfterTimeout(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true}

	if err := e.rt.Stop(context.Background(), id, 30*time.Millisecond); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertSignals(t, "SIGTERM", "SIGKILL")
	e.assertStored(t, id, StateStopped)
}

// SIGKILL 이후에도 살아 있으면 STOPPED로 기록하지 않고 에러를 반환한다
func TestStop_StillRunningAfterSigkillIsError(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true, "SIGKILL": true}

	if err := e.rt.Stop(context.Background(), id, 30*time.Millisecond); err == nil {
		t.Fatalf("expected error when container survives SIGKILL")
	}
	e.assertSignals(t, "SIGTERM", "SIGKILL")
	e.assertStored(t, id, StateRunning)
}

// 대기 중 ctx가 취소되면 곧바로 반환하고, 살아 있는 컨테이너를 STOPPED로 기록하지 않는다
func TestStop_ContextCanceledWhileWaiting(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	begin := time.Now()
	err := e.rt.Stop(ctx, id, 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stop error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("stop did not return promptly after cancel (took %s)", elapsed)
	}
	e.assertSignals(t, "SIGTERM") // 취소 후 SIGKILL로 넘어가지 않는다
	e.assertStored(t, id, StateRunning)
}

// 상위 ctx의 기한 만료도 취소와 같다
func TestStop_ContextDeadlineExceeded(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := e.rt.Stop(ctx, id, 30*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop error = %v, want context.DeadlineExceeded", err)
	}
	e.assertStored(t, id, StateRunning)
}

// 이미 취소된 ctx: runc 조회가 ctx 에러로 실패해도 그것을 "종료됨"으로 해석하지 않는다
func TestStop_AlreadyCanceledContext(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := e.rt.Stop(ctx, id, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop error = %v, want context.Canceled", err)
	}
	e.assertSignals(t)
	e.assertStored(t, id, StateRunning)
}

// runc 조회가 다른 이유로 실패한 경우에도 상태를 알 수 없으므로 STOPPED로 기록하지 않는다
func TestStop_StateFailureIsNotTreatedAsStopped(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.stateErr = errors.New("runc state failed: permission denied")

	if err := e.rt.Stop(context.Background(), id, time.Second); err == nil {
		t.Fatalf("expected error when container state is unknown")
	}
	e.assertSignals(t)
	e.assertStored(t, id, StateRunning)
}

func TestStop_KillFailureIsReported(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.killErr = errors.New("runc kill failed: permission denied")

	err := e.rt.Stop(context.Background(), id, time.Second)
	if !errors.Is(err, e.runc.killErr) {
		t.Fatalf("stop error = %v, want kill error", err)
	}
	e.assertStored(t, id, StateRunning)
}

// 스스로 종료한 컨테이너: 신호를 보내지 않고 레코드만 STOPPED로 맞춘다
func TestStop_AlreadyExitedRecordsStoppedWithoutSignal(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	meta, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.rt.Start(ctx, meta.ID); err != nil { // fakeRunc 기본 동작: start 직후 종료
		t.Fatalf("start: %v", err)
	}
	e.assertStored(t, meta.ID, StateRunning)

	if err := e.rt.Stop(ctx, meta.ID, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertSignals(t)
	e.assertStored(t, meta.ID, StateStopped)
}

// runc 컨테이너가 아예 없으면(재부팅 등) 프로세스도 없으므로 종료된 것으로 본다
func TestStop_MissingRuncContainerIsStopped(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)

	e.runc.mu.Lock()
	delete(e.runc.status, id)
	e.runc.mu.Unlock()

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertSignals(t)
	e.assertStored(t, id, StateStopped)
}

// 재부팅 등으로 runc 상태가 사라진 "유령 RUNNING": 조회에서는 STOPPED로 보이고 -f 없이 삭제된다.
// 조회는 읽기 전용이므로 저장된 레코드는 바꾸지 않는다.
func TestObserve_RunningWithoutRuncContainerIsShownStopped(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	id := e.startRunning(t)

	e.runc.mu.Lock()
	delete(e.runc.status, id) // runc가 더 이상 이 컨테이너를 모른다
	e.runc.mu.Unlock()

	meta, err := e.rt.Get(ctx, id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if meta.State != StateStopped || meta.Pid != 0 {
		t.Fatalf("observed = %s (pid %d), want STOPPED without pid", meta.State, meta.Pid)
	}
	if running, _ := e.rt.List(ctx, false); len(running) != 0 {
		t.Fatalf("ghost container must not be listed as running: %+v", running)
	}
	e.assertStored(t, id, StateRunning)

	if err := e.rt.Delete(ctx, id, false); err != nil {
		t.Fatalf("ghost container must be removable without force: %v", err)
	}
	e.assertNoTrace(t, id)
}

// CREATED는 runc 컨테이너가 없어도 그대로 둔다 (생성 중에는 레코드가 먼저 만들어지므로 정상적인 상태)
func TestObserve_CreatedWithoutRuncContainerStaysCreated(t *testing.T) {
	e := newTestEnv(t)
	const id = "abcdef012345"

	if err := e.store.Put(&ContainerMetadata{ID: id, State: StateCreated}); err != nil {
		t.Fatalf("put: %v", err)
	}
	meta, err := e.rt.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if meta.State != StateCreated {
		t.Fatalf("observed = %s, want CREATED", meta.State)
	}
}

// runc 조회가 "없음"이 아닌 이유로 실패하면 상태를 알 수 없으므로 저장된 상태를 그대로 보여준다
func TestObserve_StateFailureKeepsStoredState(t *testing.T) {
	e := newTestEnv(t)
	id := e.startRunning(t)
	e.runc.stateErr = errors.New("runc state failed: permission denied")

	meta, err := e.rt.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if meta.State != StateRunning {
		t.Fatalf("observed = %s, want the stored RUNNING", meta.State)
	}
}

func TestMissingContainerLeavesNoLockFile(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const id = "000000000000"

	if err := e.rt.Start(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("start: expected ErrNotFound, got %v", err)
	}
	if err := e.rt.Stop(ctx, id, time.Second); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stop: expected ErrNotFound, got %v", err)
	}
	if err := e.rt.Delete(ctx, id, true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete: expected ErrNotFound, got %v", err)
	}
	e.assertNoTrace(t, id)
}

// 생성 도중 중단되어 레코드만 남은 컨테이너(번들/runc 컨테이너 없음)도 rm으로 정리할 수 있어야 한다
func TestDelete_HalfCreatedContainer(t *testing.T) {
	e := newTestEnv(t)
	const id = "abcdef012345"

	if err := e.store.Put(&ContainerMetadata{ID: id, State: StateCreated}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := e.rt.Delete(context.Background(), id, false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	e.assertNoTrace(t, id)
}

// runc delete가 "없어서"가 아닌 이유로 실패하면 번들과 레코드를 남겨 다시 rm할 수 있어야 한다
func TestDelete_RuncDeleteFailureKeepsContainer(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	boom := errors.New("runc delete failed: device or resource busy")

	meta, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	e.runc.setDeleteErr(boom)
	if err := e.rt.Delete(ctx, meta.ID, true); !errors.Is(err, boom) {
		t.Fatalf("delete error = %v, want it to wrap the runc delete failure", err)
	}
	if _, err := e.store.Get(meta.ID); err != nil {
		t.Fatalf("record must survive a failed delete: %v", err)
	}
	if !e.bundle.Exists(meta.ID) {
		t.Fatalf("bundle must survive a failed delete")
	}

	// 원인이 해소되면 같은 명령으로 끝까지 정리된다
	e.runc.setDeleteErr(nil)
	if err := e.rt.Delete(ctx, meta.ID, true); err != nil {
		t.Fatalf("retry delete: %v", err)
	}
	e.assertNoTrace(t, meta.ID)
}

// 생성 실패 후 롤백까지 실패하면: 두 에러를 모두 보고하고, 남은 리소스를 rm으로 치울 수 있도록 레코드를 남긴다
func TestCreate_RollbackFailureIsReportedAndKeepsRecord(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const id = "abcdef012345"

	createFailure := errors.New("timeout waiting for pty master")
	rollbackFailure := errors.New("runc delete failed: device or resource busy")
	e.runc.waitErr = createFailure // runc create는 성공하고 그 뒤 단계가 실패한다
	e.runc.setDeleteErr(rollbackFailure)

	_, err := e.rt.Create(ctx, CreateOptions{ID: id, Terminal: true})
	if !errors.Is(err, createFailure) || !errors.Is(err, rollbackFailure) {
		t.Fatalf("create error = %v, want both the create failure and the rollback failure", err)
	}
	if _, err := e.store.Get(id); err != nil {
		t.Fatalf("record must be kept when rollback fails: %v", err)
	}

	e.runc.setDeleteErr(nil)
	if err := e.rt.Delete(ctx, id, true); err != nil {
		t.Fatalf("delete leftover container: %v", err)
	}
	e.assertNoTrace(t, id)
}

// 이미 있는 ID로 run --rm을 하면 거부하고, 원래 있던 컨테이너는 --rm으로 지우지 않는다
func TestRun_DuplicateIDWithAutoRemove(t *testing.T) {
	e := newTestEnv(t)
	e.runc.keepRunning = true
	ctx := context.Background()
	const id = "aabbccddeeff"

	if _, err := e.rt.Create(ctx, CreateOptions{ID: id}); err != nil {
		t.Fatal(err)
	}
	if err := e.rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}

	_, err := e.rt.Run(ctx, RunOptions{
		CreateOptions: CreateOptions{ID: id, AutoRemove: true},
	})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("run error = %v, want a duplicate ID error", err)
	}

	meta, err := e.rt.Get(ctx, id)
	if err != nil || meta.State != StateRunning || !e.bundle.Exists(id) || len(e.runc.deleted) != 0 {
		t.Fatalf("existing container changed: meta=%+v err=%v deleted=%v", meta, err, e.runc.deleted)
	}
}

// run --rm이 만든 컨테이너는 어디까지 진행했든 한 번만 정리한다. 정리가 실패해도 두 번 시도하거나 두 번 보고하지 않는다.
func TestRun_AutoRemoveCleansUpOnce(t *testing.T) {
	boom, busy := errors.New("boom"), errors.New("device or resource busy")
	cases := map[string]struct {
		setup   func(e *testEnv)
		wantErr error
	}{
		"finished":       {func(e *testEnv) {}, nil},
		"create failure": {func(e *testEnv) { e.runc.waitErr = boom }, boom}, // runc create는 성공하고 그 뒤 단계가 실패한다
		"start failure":  {func(e *testEnv) { e.runc.startErr = boom }, boom},
		"wait failure":   {func(e *testEnv) { e.reaper.waitErr = boom }, boom},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			tc.setup(e)
			opts := RunOptions{CreateOptions: CreateOptions{Terminal: true, AutoRemove: true}}

			res, err := e.rt.Run(context.Background(), opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error = %v, want %v", err, tc.wantErr)
			}
			if len(e.runc.deleted) != 1 || e.runc.deleted[0] != res.ID {
				t.Fatalf("deleted = %v, want only %s", e.runc.deleted, res.ID)
			}
			e.assertNoTrace(t, res.ID)

			e.runc.setDeleteErr(busy)
			res, err = e.rt.Run(context.Background(), opts)
			if (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) || !errors.Is(err, busy) || strings.Count(err.Error(), busy.Error()) != 1 {
				t.Fatalf("run error = %v, want %v and a single cleanup failure", err, tc.wantErr)
			}
			if _, err := e.store.Get(res.ID); err != nil {
				t.Fatalf("record must be kept when the cleanup fails: %v", err)
			}
		})
	}
}

// --rm 정리가 실패하면 조용히 넘어가지 않고 에러로 드러낸다 (종료 코드는 그대로 전달)
func TestRun_RemoveFailureIsReported(t *testing.T) {
	e := newTestEnv(t)
	e.reaper.exitCode = 3
	boom := errors.New("runc delete failed: device or resource busy")
	e.runc.setDeleteErr(boom)

	res, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{AutoRemove: true}})
	if !errors.Is(err, boom) {
		t.Fatalf("run error = %v, want it to wrap the cleanup failure", err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", res.ExitCode)
	}
	if _, err := e.store.Get(res.ID); err != nil {
		t.Fatalf("record must be kept when --rm cleanup fails: %v", err)
	}
}

func TestResolve_NamePrefixAndAmbiguity(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	for _, m := range []*ContainerMetadata{
		{ID: "c8a19d3f10be", Name: "box-1", State: StateCreated},
		{ID: "c8a1deadbeef", Name: "box-2", State: StateCreated},
	} {
		if err := e.store.Put(m); err != nil {
			t.Fatalf("put: %v", err)
		}
	}

	resolves := map[string]string{
		"c8a19d3f10be": "c8a19d3f10be", // 전체 ID
		"box-2":        "c8a1deadbeef", // 이름
		"c8a19d":       "c8a19d3f10be", // 유일한 접두어
	}
	for ref, want := range resolves {
		meta, err := e.rt.Get(ctx, ref)
		if err != nil || meta.ID != want {
			t.Fatalf("Get(%q) = %v, %v; want id %s", ref, meta, err, want)
		}
	}

	// 존재하지 않는 대상 / 경로 조작 / 너무 짧은 접두어는 not found
	for _, ref := range []string{".", "..", "../containers", "non-existent", "c8a", "000000000000"} {
		if err := e.rt.Delete(ctx, ref, true); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("Delete(%q): expected ErrNotFound, got %v", ref, err)
		}
	}
	if err := e.rt.Delete(ctx, "", true); err == nil {
		t.Fatalf("expected error for empty reference")
	}

	// 접두어 "c8a1"은 두 컨테이너에 일치 → 임의로 고르지 않고 에러 (not found와는 구분된다)
	if err := e.rt.Delete(ctx, "c8a1", true); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ambiguity error for 'c8a1', got %v", err)
	}

	// 실패한 요청들은 아무것도 지우지 않았어야 한다
	if list, _ := e.store.List(); len(list) != 2 {
		t.Fatalf("containers were deleted by failed references: %+v", list)
	}

	// 이름으로 삭제하면 해당 컨테이너만 지워진다
	if err := e.rt.Delete(ctx, "box-1", false); err != nil {
		t.Fatalf("delete by name: %v", err)
	}
	if list, _ := e.store.List(); len(list) != 1 || list[0].ID != "c8a1deadbeef" {
		t.Fatalf("unexpected containers after delete: %+v", list)
	}
}

// 이름은 유일해야 한다: 같은 이름의 두 번째 생성은 흔적 없이 거부되고, 삭제하면 이름을 다시 쓸 수 있다
func TestCreate_DuplicateNameIsRejected(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	first, err := e.rt.Create(ctx, CreateOptions{Name: "web"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := e.rt.Create(ctx, CreateOptions{Name: "web"}); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("second create error = %v, want ErrNameInUse", err)
	}
	if _, err := e.rt.Run(ctx, RunOptions{CreateOptions: CreateOptions{Name: "web"}, Detach: true}); !errors.Is(err, ErrNameInUse) {
		t.Fatalf("run error = %v, want ErrNameInUse", err)
	}
	list, err := e.store.List()
	if err != nil || len(list) != 1 || list[0].ID != first.ID {
		t.Fatalf("rejected creates must leave only the first container: %+v, %v", list, err)
	}
	if ids, _ := e.bundle.List(); len(ids) != 1 {
		t.Fatalf("rejected creates must not leave bundles behind: %v", ids)
	}

	// 다른 이름과 이름 없는 컨테이너는 영향받지 않는다
	other, err := e.rt.Create(ctx, CreateOptions{Name: "db"})
	if err != nil {
		t.Fatalf("create with a different name: %v", err)
	}
	unnamed1, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create unnamed: %v", err)
	}
	unnamed2, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create second unnamed: %v", err)
	}

	// 삭제하면 이름이 풀린다
	if err := e.rt.Delete(ctx, "web", false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	again, err := e.rt.Create(ctx, CreateOptions{Name: "web"})
	if err != nil {
		t.Fatalf("name must be reusable after delete: %v", err)
	}

	for _, id := range []string{other.ID, unnamed1.ID, unnamed2.ID, again.ID} {
		if err := e.rt.Delete(ctx, id, false); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
	e.assertNoTrace(t, first.ID) // 이름 잠금 파일도 남지 않는다
}

// 동시에 같은 이름으로 생성하면 정확히 하나만 성공한다
func TestCreate_ConcurrentSameNameOnlyOneWins(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const workers = 8

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.rt.Create(ctx, CreateOptions{Name: "same"})
		}(i)
	}
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case !errors.Is(err, ErrNameInUse):
			t.Fatalf("unexpected create error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d creates succeeded with the same name, want exactly 1", succeeded)
	}
	if list, _ := e.store.List(); len(list) != 1 {
		t.Fatalf("store has %d containers, want 1", len(list))
	}
}

// 이름 유일성 도입 이전에 만들어진 중복 이름 레코드: 임의로 고르지 않고 모호함으로 보고한다
func TestResolve_DuplicateNameIsAmbiguous(t *testing.T) {
	e := newTestEnv(t)
	for _, id := range []string{"aaaaaaaaaaaa", "bbbbbbbbbbbb"} {
		if err := e.store.Put(&ContainerMetadata{ID: id, Name: "dup", State: StateCreated}); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if err := e.rt.Start(context.Background(), "dup"); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
}

func TestDelete_RefusesRunningWithoutForce(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	meta, err := e.rt.Create(ctx, CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	e.runc.mu.Lock()
	e.runc.status[meta.ID] = runc.StatusRunning
	e.runc.mu.Unlock()

	if err := e.rt.Delete(ctx, meta.ID, false); err == nil {
		t.Fatalf("expected error deleting a running container without force")
	}
	if _, err := e.store.Get(meta.ID); err != nil {
		t.Fatalf("record must survive a refused delete: %v", err)
	}
	if err := e.rt.Delete(ctx, meta.ID, true); err != nil {
		t.Fatalf("force delete: %v", err)
	}
	e.assertNoTrace(t, meta.ID)
}

// 이미지가 지정한 종료 신호(StopSignal)는 레코드에 남아, 다른 gocker 프로세스가 실행하는 stop에서도 쓰인다
func TestStop_UsesImageStopSignal(t *testing.T) {
	e := newTestEnv(t)
	impl := e.rt.(*runcRuntime)
	impl.stopPollInterval = 5 * time.Millisecond
	e.runc.keepRunning = true
	e.runc.ignoreSignals = map[string]bool{"SIGQUIT": true} // 무시하면 SIGKILL로 넘어가는 것도 함께 확인한다

	ctx := context.Background()
	meta, err := e.rt.Create(ctx, CreateOptions{StopSignal: "SIGQUIT"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.rt.Start(ctx, meta.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := e.rt.Stop(ctx, meta.ID, 30*time.Millisecond); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertSignals(t, "SIGQUIT", "SIGKILL")
	e.assertStored(t, meta.ID, StateStopped)
}

func TestRun_CancelUsesImageStopSignal(t *testing.T) {
	e, ctx := cancelEnv(t, 30*time.Millisecond, map[string]int{"SIGINT": 3})

	res, err := e.rt.Run(ctx, RunOptions{CreateOptions: CreateOptions{StopSignal: "SIGINT"}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", res.ExitCode)
	}
	assertEvents(t, e, "signal:SIGINT")
}

// 프로세스 설정은 config.json에 그대로 전달되고, 비밀번호가 있을 수 있으므로 다른 사용자가 읽을 수 없어야 한다
func TestCreate_ProcessSettingsReachConfig(t *testing.T) {
	e := newTestEnv(t)
	meta, err := e.rt.Create(context.Background(), CreateOptions{
		Command:    []string{"/entry.sh", "serve"},
		Env:        []string{"PASSWORD=secret"},
		WorkingDir: "/data",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	path := e.layout.ConfigPath(meta.ID)
	spec, err := oci.NewSpecBuilder().LoadFromFile(path)
	if err != nil {
		t.Fatalf("load config.json: %v", err)
	}
	if got := strings.Join(spec.Process.Args, " "); got != "/entry.sh serve" {
		t.Errorf("args = %q", got)
	}
	if spec.Process.Cwd != "/data" {
		t.Errorf("cwd = %q", spec.Process.Cwd)
	}
	if got := strings.Join(spec.Process.Env, " "); !strings.Contains(got, "PASSWORD=secret") || !strings.Contains(got, "PATH=") {
		t.Errorf("env = %q", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("config.json must be readable by root only (info=%v, err=%v)", fi, err)
	}
}

// liveShimEnv : 컨테이너가 끝날 때까지 shim이 살아 있는 환경. 컨테이너는 start 후 실행 중으로 남고,
// 신호나 삭제로 끝나면 exitCodes에 정한 종료 코드로 shim의 Wait가 풀린다.
func liveShimEnv(t *testing.T, exitCodes map[string]int) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	for _, rt := range []*runcRuntime{e.rt.(*runcRuntime), e.shims.rt} {
		rt.stopPollInterval = 5 * time.Millisecond
		rt.killWaitTimeout = 100 * time.Millisecond
		rt.shimStopTimeout = 50 * time.Millisecond
	}
	e.shims.alive = make(chan error, 1)
	e.runc.keepRunning = true
	e.shimReaper.keepRunning()
	e.runc.onStopped = func(signal string) { e.shimReaper.release(exitCodes[signal]) }
	t.Cleanup(func() { // 임시 디렉터리가 지워지기 전에 shim이 마지막 기록을 마치게 한다
		e.runc.closeOutput()
		e.shimReaper.release(0)
		e.shims.wg.Wait()
	})
	return e
}

func (e *testEnv) runDetached(t *testing.T, opts ...CreateOptions) string {
	t.Helper()
	run := RunOptions{Detach: true}
	if len(opts) > 0 {
		run.CreateOptions = opts[0]
	}
	res, err := e.rt.Run(context.Background(), run)
	if err != nil {
		t.Fatalf("run -d: %v", err)
	}
	return res.ID
}

func (e *testEnv) waitShim(t *testing.T) error {
	t.Helper()
	select {
	case err := <-e.shims.alive:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("shim did not end")
		return nil
	}
}

func (e *testEnv) assertExitCode(t *testing.T, id string, want int) {
	t.Helper()
	stored, err := e.store.Get(id)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if stored.State != StateStopped || stored.ExitCode == nil || *stored.ExitCode != want {
		t.Fatalf("record = %s with exit code %v, want STOPPED with %d", stored.State, stored.ExitCode, want)
	}
}

// 백그라운드 컨테이너가 스스로 끝나면, gocker가 이미 끝난 뒤라도 shim이 종료 코드와 시각을 기록한다
func TestShim_RecordsExitOfDetachedContainer(t *testing.T) {
	e := liveShimEnv(t, nil)
	adoptedBeforeCreate := -1
	e.runc.onCreate = func() { adoptedBeforeCreate = e.shimReaper.adoptCount() }

	id := e.runDetached(t)
	if adoptedBeforeCreate != 1 {
		t.Fatalf("the shim must become a subreaper before runc create (adopt count = %d)", adoptedBeforeCreate)
	}
	e.assertStored(t, id, StateRunning)

	e.shimReaper.release(7)
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	e.assertExitCode(t, id, 7)
	stored, _ := e.store.Get(id)
	if stored.StartedAt.IsZero() || stored.FinishedAt.Before(stored.StartedAt) {
		t.Fatalf("start and finish times must be recorded in order: %s, %s", stored.StartedAt, stored.FinishedAt)
	}
	assertEvents(t, e) // 스스로 끝난 컨테이너에는 신호를 보내지 않는다
}

// readLogs : 지금까지의 로그. 표준 출력과 표준 에러를 나눠서 돌려준다
func (e *testEnv) readLogs(t *testing.T, id string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := e.rt.Logs(context.Background(), id, LogOptions{Stdout: &out, Stderr: &errOut}); err != nil {
		t.Fatalf("logs: %v", err)
	}
	return out.String(), errOut.String()
}

// 가상 터미널이 없는 컨테이너의 출력은 shim이 파이프로 받아, 출처와 시각을 붙여 container.log에 남긴다
func TestShim_LogsOutputWithTimeAndStream(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.holdOutput = true
	begin := time.Now()
	id := e.runDetached(t)
	_ = e.runc.write(logs.Stdout, "to stdout\n")
	_ = e.runc.write(logs.Stderr, "to stderr\n")
	e.runc.closeOutput()
	e.shimReaper.release(0)
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}

	if out, errOut := e.readLogs(t, id); out != "to stdout\n" || errOut != "to stderr\n" {
		t.Fatalf("stdout = %q, stderr = %q", out, errOut)
	}
	var out bytes.Buffer
	if err := e.rt.Logs(context.Background(), id, LogOptions{Timestamps: true, Stdout: &out, Stderr: io.Discard}); err != nil {
		t.Fatalf("logs -t: %v", err)
	}
	stamp, text, _ := strings.Cut(out.String(), " ")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || text != "to stdout\n" || at.Before(begin) || at.After(time.Now()) {
		t.Fatalf("line with timestamp = %q (%v)", out.String(), err)
	}
}

// create -t: 터미널은 shim이 컨테이너가 끝날 때까지 쥐고 있고, 거기서 나온 출력을 container.log로 옮긴다
func TestShim_KeepsTerminalAndLogsOutput(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.output = "hello from pty\r\n"
	ctx := context.Background()

	meta, err := e.rt.Create(ctx, CreateOptions{Terminal: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.runc.write(logs.Stdout, "before start\r\n"); err != nil {
		t.Fatalf("the terminal must stay open after create returns: %v", err)
	}
	if err := e.rt.Start(ctx, meta.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	e.shimReaper.release(5)
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	e.assertExitCode(t, meta.ID, 5)
	if out, _ := e.readLogs(t, meta.ID); out != "before start\r\nhello from pty\r\n" {
		t.Fatalf("logs = %q", out)
	}
}

// 종료 코드가 보이는 순간에는 container.log도 완성되어 있다
func TestShim_LogIsCompleteWhenExitIsRecorded(t *testing.T) {
	for name, tty := range map[string]bool{"pipe": false, "terminal": true} {
		t.Run(name, func(t *testing.T) {
			e := liveShimEnv(t, nil)
			e.runc.holdOutput = true
			var id, seen string
			e.shims.rt.store = exitHook{e.store, func() { seen, _ = e.readLogs(t, id) }}

			id = e.runDetached(t, CreateOptions{Terminal: tty})
			// 컨테이너가 끝났을 때 마지막 출력이 아직 옮겨지지 않은 상황
			time.AfterFunc(100*time.Millisecond, func() {
				_ = e.runc.write(logs.Stdout, "last words\n")
				e.runc.closeOutput()
			})
			e.shimReaper.release(0)
			if err := e.waitShim(t); err != nil {
				t.Fatalf("shim: %v", err)
			}
			if seen != "last words\n" {
				t.Fatalf("log = %q when the exit code was recorded", seen)
			}
		})
	}
}

// unpackFunc : rootfs를 푸는 대신 함수를 부르는 RootFSSource
type unpackFunc func(dir string) error

func (f unpackFunc) Unpack(_ context.Context, dir string) error { return f(dir) }

// 로그를 쓰지 못해도 컨테이너는 멈추지 않고 종료 코드도 기록된다. 이유는 shim이 (shim.log에) 남긴다.
func TestShim_ReportsLostOutput(t *testing.T) {
	for name, tty := range map[string]bool{"pipe": false, "terminal": true} {
		t.Run(name, func(t *testing.T) {
			e := liveShimEnv(t, nil)
			e.runc.output = "hello\n"
			fullDisk := unpackFunc(func(dir string) error { // 쓸 때마다 "공간 없음"으로 실패하는 장치
				return os.Symlink("/dev/full", filepath.Join(filepath.Dir(dir), bundle.LogFileName))
			})

			id := e.runDetached(t, CreateOptions{Terminal: tty, RootFS: fullDisk})
			e.shimReaper.release(3)
			if err := e.waitShim(t); !errors.Is(err, unix.ENOSPC) {
				t.Fatalf("shim error = %v, want the reason the output was lost", err)
			}
			e.assertExitCode(t, id, 3)
		})
	}
}

// container.log에는 애플리케이션의 출력이 그대로 남으므로 소유자만 읽을 수 있어야 한다. umask와 상관없고, 이미 있던 파일도 마찬가지다.
func TestContainerLog_Private(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0))

	readable := unpackFunc(func(dir string) error {
		return os.WriteFile(filepath.Join(filepath.Dir(dir), bundle.LogFileName), nil, 0666)
	})
	for name, rootfs := range map[string]RootFSSource{"new": nil, "existing": readable} {
		t.Run(name, func(t *testing.T) {
			e := liveShimEnv(t, nil)
			e.runc.output = "hello\n"
			id := e.runDetached(t, CreateOptions{RootFS: rootfs})
			info, err := os.Stat(e.layout.LogFilePath(id))
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0600 {
				t.Fatalf("container.log mode=%#o, want 0600", mode)
			}

			e.shimReaper.release(0)
			if err := e.waitShim(t); err != nil {
				t.Fatalf("shim: %v", err)
			}
			var out bytes.Buffer
			if err := e.rt.Logs(context.Background(), id, LogOptions{Stdout: &out}); err != nil || out.String() != "hello\n" {
				t.Fatalf("logs = %q, %v; the owner must be able to read them", out.String(), err)
			}
		})
	}
}

// 출력을 기록할 수 없으면 컨테이너를 만들지 않는다
func TestShim_LogOpenFailureFailsCreate(t *testing.T) {
	e := liveShimEnv(t, nil)
	const id = "abcdef012345"
	blocked := unpackFunc(func(dir string) error {
		return os.Mkdir(filepath.Join(filepath.Dir(dir), bundle.LogFileName), 0755)
	})

	if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id, RootFS: blocked}); !errors.Is(err, unix.EISDIR) {
		t.Fatalf("create error = %v, want the reason container.log cannot be opened", err)
	}
	if err := e.waitShim(t); err == nil {
		t.Fatalf("the shim must fail as well")
	}
	e.assertNoTrace(t, id)
}

// processRunc : 네임스페이스 없이 프로세스만 띄우는 runc. 실제 runc처럼 create는 바로 끝나고 "컨테이너"는 남아서 출력을 계속한다.
const processRunc = `#!/bin/sh
case "$1" in
--log) sh "$(dirname "$0")/container.sh" & echo $! > "$7" ;; # --log <파일> create --bundle <디렉터리> --pid-file <파일> <id>
state) echo '{"status":"created"}' ;; # 저장된 상태를 그대로 쓰게 한다
esac
`

// 실제 프로세스와 파이프로 확인한다: runc create가 출력을 기다리지 않고 끝나고, 큰 출력도 모두 기록되고, 출력의 끝을 놓치지 않는다
func TestShim_WithRealProcess(t *testing.T) {
	dir := t.TempDir()
	container := `sleep 0.2
echo "flags $(awk '/^flags/{print $2}' /proc/self/fdinfo/1)"
seq 1 50000
echo oops >&2
exit 9
`
	for name, content := range map[string]string{"runc": processRunc, "container.sh": container} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0755); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	bm := bundle.NewBundleManager(newLayout(t))
	rc := runc.NewRuncClient(filepath.Join(dir, "runc"))
	st := store.NewFileStore(bm.Layout().StateDir())
	shims := &fakeLauncher{
		rt:    NewContainerRuntime(bm, nil, rc, st, reaper.New(), nil).(*runcRuntime),
		alive: make(chan error, 1),
		ctx:   context.Background(),
	}
	e := &testEnv{rt: NewContainerRuntime(bm, nil, rc, st, nil, shims), shims: shims, store: st}

	begin := time.Now()
	id := e.runDetached(t)
	if elapsed := time.Since(begin); elapsed > 150*time.Millisecond {
		t.Errorf("run -d took %s: it must not wait for the container's output", elapsed)
	}
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	e.assertExitCode(t, id, 9)
	// 컨테이너가 끝나면 출력의 끝(EOF)이 바로 온다. shim이 파이프의 쓰는 쪽을 쥐고 있으면 더 나올까 봐 기다리게 된다.
	if stored, _ := e.store.Get(id); time.Since(stored.FinishedAt) >= outputDrainTimeout {
		t.Errorf("the shim took %s to finish after the container ended", time.Since(stored.FinishedAt))
	}

	out, errOut := e.readLogs(t, id)
	flags, numbers, _ := strings.Cut(strings.TrimPrefix(out, "flags "), "\n")
	if mode, err := strconv.ParseInt(flags, 8, 64); err != nil || mode&unix.O_NONBLOCK != 0 {
		t.Errorf("the container's stdout must be blocking, flags = %q", flags) // 아니면 파이프가 찼을 때 출력을 잃는다
	}
	if lines := strings.Fields(numbers); len(lines) != 50000 || lines[49999] != "50000" || errOut != "oops\n" {
		t.Errorf("logged %d of 50000 lines, stderr = %q", len(lines), errOut)
	}
}

// 컨테이너를 만들지 못하면 원인을 gocker에 알리고 끝난다. gocker는 흔적을 남기지 않는다.
func TestShim_CreateFailureIsReported(t *testing.T) {
	e := liveShimEnv(t, nil)
	boom := errors.New("no such file or directory")
	e.runc.createErr = boom
	const id = "abcdef012345"

	begin := time.Now()
	if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id}); !errors.Is(err, boom) {
		t.Fatalf("create error = %v, want the shim's failure", err)
	}
	if elapsed := time.Since(begin); elapsed >= outputDrainTimeout {
		t.Fatalf("create failed after %s: there is no output to wait for", elapsed)
	}
	if err := e.waitShim(t); !errors.Is(err, boom) {
		t.Fatalf("shim error = %v, want the failure", err)
	}
	e.assertNoTrace(t, id)
}

// 결과를 알리기 전에 gocker가 죽으면 맡을 이유가 없는 runc 컨테이너를 지우고 끝난다. 남은 레코드와 번들은 rm으로 정리된다.
func TestShim_GockerDiedBeforeReady(t *testing.T) {
	e := newTestEnv(t)
	meta, err := e.rt.Create(context.Background(), CreateOptions{Terminal: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	broken := errors.New("broken pipe")
	var stray *os.File // 컨테이너가 죽어도 닫히지 않는 복제본으로 master가 닫혔는지 확인한다
	err = e.shims.rt.Shim(context.Background(), meta.ID, func(error) error {
		stray = dupFile(e.runc.console.slave)
		return broken
	})
	defer stray.Close()
	if !errors.Is(err, broken) {
		t.Fatalf("shim error = %v, want the report failure", err)
	}
	assertEvents(t, e, "delete")
	if _, err := stray.Write([]byte("x")); err == nil {
		t.Fatalf("the terminal must be closed when the shim gives up")
	}
	if err := e.rt.Delete(context.Background(), meta.ID, false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	e.assertNoTrace(t, meta.ID)
}

// shim이 SIGTERM을 받으면(시스템 종료 등) 컨테이너를 stop과 같은 절차로 끝내고 종료 코드를 기록한다
func TestShim_TerminationStopsContainer(t *testing.T) {
	e := liveShimEnv(t, map[string]int{"SIGKILL": 137})
	e.runc.ignoreSignals = map[string]bool{"SIGTERM": true}
	ctx, terminate := context.WithCancel(context.Background())
	defer terminate()
	e.shims.ctx = ctx

	id := e.runDetached(t)
	terminate()
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	assertEvents(t, e, "signal:SIGTERM", "signal:SIGKILL")
	e.assertExitCode(t, id, 137)
}

// stop은 shim이 종료 코드를 기록한 뒤에 반환한다
func TestStop_ReturnsAfterShimRecordsExitCode(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.onStopped = func(string) { // 컨테이너가 끝난 것을 shim이 조금 늦게 알아챈다
		time.AfterFunc(100*time.Millisecond, func() { e.shimReaper.release(143) })
	}
	id := e.runDetached(t)

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertExitCode(t, id, 143)
}

// rm -f는 shim까지 끝난 뒤에 반환한다. 늦게 끝난 shim이 잠금 파일을 되살리지 않는다.
func TestDelete_ReturnsAfterShimEnds(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runDetached(t)
	time.AfterFunc(100*time.Millisecond, func() { e.shimReaper.release(137) }) // runc delete -f로 죽은 프로세스

	if err := e.rt.Delete(context.Background(), id, true); err != nil {
		t.Fatalf("delete: %v", err)
	}
	select {
	case err := <-e.shims.alive:
		if err != nil {
			t.Fatalf("shim: %v", err)
		}
	default:
		t.Fatalf("Delete returned while the shim was still running")
	}
	e.assertNoTrace(t, id)
}

// shim이 끝나지 않으면 무한정 기다리지 않고 알린다. 컨테이너가 중지된 사실은 기록되어 있다.
func TestStop_StuckShimIsReported(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.rt.(*runcRuntime).shimExitTimeout = 50 * time.Millisecond
	e.runc.onStopped = nil // shim이 컨테이너의 종료를 알아채지 못한다
	id := e.runDetached(t)

	if err := e.rt.Stop(context.Background(), id, time.Second); err == nil {
		t.Fatalf("expected an error when the shim does not end")
	}
	e.assertStored(t, id, StateStopped)
}

// 시작하지 않고 끝난 컨테이너에는 종료 코드가 없다. 끝난 것은 사용자의 명령이 아니라 시작을 기다리던 runc다.
func TestShim_NeverStartedContainerHasNoExitCode(t *testing.T) {
	e := liveShimEnv(t, map[string]int{"SIGTERM": 2})
	meta, err := e.rt.Create(context.Background(), CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := e.rt.Stop(context.Background(), meta.ID, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stored, err := e.store.Get(meta.ID)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if stored.State != StateStopped || stored.ExitCode != nil || !stored.FinishedAt.IsZero() {
		t.Fatalf("record = %+v, want STOPPED without an exit code", stored)
	}
}

// run -d --rm: 컨테이너가 스스로 끝나면 shim이 흔적 없이 지운다
func TestShim_AutoRemovesFinishedContainer(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runDetached(t, CreateOptions{AutoRemove: true})
	e.assertStored(t, id, StateRunning)

	e.shimReaper.release(7)
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	assertEvents(t, e, "delete")
	e.assertNoTrace(t, id)
}

// 지우지 못하면 이유를 남기고, 종료 코드가 기록된 레코드를 남겨 rm으로 다시 지울 수 있게 한다
func TestShim_AutoRemoveFailureKeepsRecord(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runDetached(t, CreateOptions{AutoRemove: true})
	boom := errors.New("runc delete failed: device or resource busy")
	e.runc.setDeleteErr(boom)

	e.shimReaper.release(7)
	if err := e.waitShim(t); !errors.Is(err, boom) {
		t.Fatalf("shim error = %v, want the reason the container was not removed", err)
	}
	e.assertExitCode(t, id, 7)

	e.runc.setDeleteErr(nil)
	if err := e.rt.Delete(context.Background(), id, true); err != nil {
		t.Fatalf("delete: %v", err)
	}
	e.assertNoTrace(t, id)
}

// stop은 --rm 컨테이너가 지워진 뒤에 반환한다. 큰 이미지는 지우는 데 오래 걸리므로 보통의 제한 시간보다 더 기다린다.
func TestStop_AutoRemoveReturnsAfterRemoval(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.rt.(*runcRuntime).shimExitTimeout = 20 * time.Millisecond
	e.runc.onStopped = func(string) {
		time.AfterFunc(150*time.Millisecond, func() { e.shimReaper.release(143) })
	}
	id := e.runDetached(t, CreateOptions{AutoRemove: true})

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertNoTrace(t, id)
}

// 사용자가 rm -f로 먼저 지웠으면 shim은 할 일이 없고, 에러도 아니다
func TestDelete_AutoRemoveContainer(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runDetached(t, CreateOptions{AutoRemove: true})
	time.AfterFunc(50*time.Millisecond, func() { e.shimReaper.release(137) })

	if err := e.rt.Delete(context.Background(), id, true); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	e.assertNoTrace(t, id)
}

// run -d --rm에서 시작에 실패하면 gocker가 바로 치운다. 남아 있던 shim도 조용히 끝난다.
// shim이 끝나려면 컨테이너 잠금이 필요하므로, 잠금을 쥔 채 shim을 기다리면 안 된다.
func TestRun_DetachWithRemoveStartFailure(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.rt.(*runcRuntime).shimRemoveTimeout = time.Second
	boom := errors.New("start failed")
	e.runc.startErr = boom
	time.AfterFunc(50*time.Millisecond, func() { e.shimReaper.release(137) }) // runc delete -f로 죽은 프로세스

	res, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{AutoRemove: true}, Detach: true})
	if !errors.Is(err, boom) || strings.Contains(err.Error(), "in charge") {
		t.Fatalf("run error = %v, want only the start failure", err)
	}
	if err := e.waitShim(t); err != nil {
		t.Fatalf("shim: %v", err)
	}
	e.assertNoTrace(t, res.ID)
}

// foregroundEnv : 포그라운드 run이 컨테이너가 끝나기를 기다리는 환경. 컨테이너는 start 후 실행 중으로 남고,
// 신호로 끝나면 run은 그것을 100ms 늦게 알아채 exitCode를 받는다.
func foregroundEnv(t *testing.T, exitCode int) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	impl := e.rt.(*runcRuntime)
	impl.stopPollInterval = 5 * time.Millisecond
	impl.killWaitTimeout = 100 * time.Millisecond
	e.runc.keepRunning = true
	e.reaper.keepRunning()
	e.runc.onStopped = func(string) {
		time.AfterFunc(100*time.Millisecond, func() { e.reaper.release(exitCode) })
	}
	return e
}

// runForeground : 다른 터미널에서 실행 중인 포그라운드 run. 컨테이너가 실행 중이 되면 반환한다. wait는 run이 반환한 값을 기다려 돌려준다.
func (e *testEnv) runForeground(t *testing.T, opts RunOptions) (id string, wait func() (RunResult, error)) {
	t.Helper()
	opts.ID = "aabbccddeeff"
	var res RunResult
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err = e.rt.Run(context.Background(), opts)
	}()
	t.Cleanup(func() { // 임시 디렉터리가 지워지기 전에 run이 마지막 기록을 마치게 한다
		e.reaper.release(0)
		<-done
	})
	wait = func() (RunResult, error) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("run did not return")
		}
		return res, err
	}

	for begin := time.Now(); time.Since(begin) < 5*time.Second; time.Sleep(time.Millisecond) {
		if meta, err := e.store.Get(opts.ID); err == nil && meta.State == StateRunning {
			return opts.ID, wait
		}
	}
	t.Fatalf("the container did not start")
	return "", nil
}

// 포그라운드 run도 shim과 같은 잠금을 쥔다. 그래서 다른 터미널의 stop은 종료 코드가 기록된 뒤에 반환한다.
func TestStop_ForegroundReturnsAfterExitCodeIsRecorded(t *testing.T) {
	e := foregroundEnv(t, 143)
	id, wait := e.runForeground(t, RunOptions{})

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertExitCode(t, id, 143)
	if res, err := wait(); err != nil || res.ExitCode != 143 {
		t.Fatalf("run = %+v, %v; want exit code 143", res, err)
	}
}

// slowRemoval : 컨테이너를 지우는 데 시간이 걸리는 저장소 (파일이 많은 이미지)
type slowRemoval struct{ store.ContainerStore }

func (s slowRemoval) Delete(id string) error {
	time.Sleep(100 * time.Millisecond)
	return s.ContainerStore.Delete(id)
}

// --rm이면 지워진 뒤에 반환한다. 지우는 데 오래 걸릴 수 있으므로 보통의 제한 시간보다 더 기다린다.
func TestStop_ForegroundAutoRemoveReturnsAfterRemoval(t *testing.T) {
	e := foregroundEnv(t, 143)
	impl := e.rt.(*runcRuntime)
	impl.shimExitTimeout = 20 * time.Millisecond
	impl.store = slowRemoval{e.store}
	id, wait := e.runForeground(t, RunOptions{CreateOptions: CreateOptions{AutoRemove: true}})

	if err := e.rt.Stop(context.Background(), id, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertNoTrace(t, id)
	if res, err := wait(); err != nil || res.ExitCode != 143 {
		t.Fatalf("run = %+v, %v; want exit code 143", res, err)
	}
}

// 출력을 받는 쪽이 멈춰 있어도(예: 넘기지 않은 less) stop은 기다리지 않는다. 지우는 일은 이미 끝나 있다.
func TestStop_DoesNotWaitForForegroundOutput(t *testing.T) {
	e := foregroundEnv(t, 143)
	e.rt.(*runcRuntime).shimRemoveTimeout = 2 * time.Second
	e.runc.output = "hello from pty\r\n"
	unblock := make(chan struct{})
	stuck := writerFunc(func(p []byte) (int, error) {
		<-unblock
		return len(p), nil
	})
	id, wait := e.runForeground(t, RunOptions{CreateOptions: CreateOptions{Terminal: true, AutoRemove: true}, Stdout: stuck})

	err := e.rt.Stop(context.Background(), id, time.Second)
	close(unblock)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	e.assertNoTrace(t, id)
	if res, err := wait(); err != nil || res.ExitCode != 143 {
		t.Fatalf("run = %+v, %v; want exit code 143", res, err)
	}
}

// run이 할 일을 마치지 못하면(예: Ctrl+Z로 멈춤) 무한정 기다리지 않고 알린다. 컨테이너가 중지된 사실은 기록되어 있다.
func TestStop_StuckForegroundRunIsReported(t *testing.T) {
	e := foregroundEnv(t, 0)
	e.rt.(*runcRuntime).shimExitTimeout = 50 * time.Millisecond
	e.runc.onStopped = nil // run이 컨테이너의 종료를 알아채지 못한다
	id, wait := e.runForeground(t, RunOptions{})

	if err := e.rt.Stop(context.Background(), id, time.Second); err == nil {
		t.Fatalf("expected an error when the foreground run does not finish")
	}
	e.assertStored(t, id, StateStopped)

	e.reaper.release(143) // 다시 움직이면 남은 일을 마친다
	if res, err := wait(); err != nil || res.ExitCode != 143 {
		t.Fatalf("run = %+v, %v; want exit code 143", res, err)
	}
	e.assertExitCode(t, id, 143)
}

// rm -f도 run이 할 일을 마친 뒤에 반환한다. 늦게 깨어난 run이 잠금 파일을 되살리지 않는다.
func TestDelete_ForegroundReturnsAfterRunFinishes(t *testing.T) {
	e := foregroundEnv(t, 0)
	id, wait := e.runForeground(t, RunOptions{})
	var ended atomic.Bool
	time.AfterFunc(100*time.Millisecond, func() { // runc delete -f로 죽은 프로세스
		ended.Store(true)
		e.reaper.release(137)
	})

	if err := e.rt.Delete(context.Background(), id, true); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !ended.Load() {
		t.Fatalf("Delete returned while the foreground run was still in charge of the container")
	}
	e.assertNoTrace(t, id)
	if res, err := wait(); err != nil || res.ExitCode != 137 {
		t.Fatalf("run = %+v, %v; want exit code 137", res, err)
	}
}

// afterFirstUnlock : 컨테이너 잠금이 처음 풀리는 순간에 after를 부르는 저장소. 그때 끼어든 다른 gocker 프로세스를 흉내 낸다.
type afterFirstUnlock struct {
	store.ContainerStore
	after func()
}

func (s *afterFirstUnlock) Lock(id string) (func(), error) {
	unlock, err := s.ContainerStore.Lock(id)
	if err != nil {
		return nil, err
	}
	return func() {
		unlock()
		if f := s.after; f != nil {
			s.after = nil
			f()
		}
	}, nil
}

// run하는 도중에 다른 gocker가 같은 컨테이너를 start해도, 한쪽만 성공하고 실행 중인 컨테이너는 지워지지 않는다
func TestRun_ConcurrentStartPreservesContainer(t *testing.T) {
	for _, detach := range []bool{true, false} {
		t.Run(fmt.Sprintf("detach=%t", detach), func(t *testing.T) {
			e := newTestEnv(t)
			e.runc.keepRunning = true
			ctx := context.Background()
			var startErr error
			e.rt.(*runcRuntime).store = &afterFirstUnlock{e.store, func() {
				startErr = e.rt.Start(ctx, "box")
			}}

			res, runErr := e.rt.Run(ctx, RunOptions{Detach: detach, CreateOptions: CreateOptions{Name: "box"}})
			meta, err := e.rt.Get(ctx, res.ID)
			if err != nil || meta.State != StateRunning || !e.bundle.Exists(res.ID) || len(e.runc.deleted) != 0 {
				t.Fatalf("Start=%v Run=%v Get=%v deleted=%v", startErr, runErr, err, e.runc.deleted)
			}
			if runErr != nil || startErr == nil || !strings.Contains(startErr.Error(), "already running") {
				t.Fatalf("Run=%v Start=%v, want only Run to start the container", runErr, startErr)
			}
		})
	}
}

// 실제로 동시에 실행해도 같다. 끼어드는 start는 컨테이너를 만드는 동안 시작해 잠금을 기다린다.
func TestRun_RacingStartNeverRemovesContainer(t *testing.T) {
	for i := range 20 {
		e := newTestEnv(t)
		e.runc.keepRunning = true
		const id = "aabbccddeeff"
		started := make(chan error, 1)
		e.runc.onCreate = func() { go func() { started <- e.rt.Start(context.Background(), id) }() }

		_, runErr := e.rt.Run(context.Background(), RunOptions{Detach: i%2 == 0, CreateOptions: CreateOptions{ID: id}})
		startErr := <-started
		if (runErr == nil) == (startErr == nil) {
			t.Fatalf("Run=%v Start=%v, want exactly one to succeed", runErr, startErr)
		}
		if _, err := e.store.Get(id); err != nil || len(e.runc.deleted) != 0 {
			t.Fatalf("started container was removed: Run=%v Start=%v Get=%v deleted=%v", runErr, startErr, err, e.runc.deleted)
		}
	}
}

// 시작하지 못한 컨테이너는 잠금을 풀기 전에 지운다. 기다리던 start는 지워질 컨테이너를 시작하지 않고 "찾을 수 없음"을 받는다.
func TestRun_StartFailureCleansUpBeforeOthersCanStart(t *testing.T) {
	for _, detach := range []bool{true, false} {
		t.Run(fmt.Sprintf("detach=%t", detach), func(t *testing.T) {
			e := newTestEnv(t)
			boom := errors.New("start failed")
			e.runc.startErr = boom
			const id = "aabbccddeeff"
			var startErr error
			impl := e.rt.(*runcRuntime)
			impl.store = &afterFirstUnlock{e.store, func() {
				startErr = impl.start(context.Background(), id) // ID는 이미 알고 있고 잠금만 기다리던 start
			}}

			_, err := e.rt.Run(context.Background(), RunOptions{Detach: detach, CreateOptions: CreateOptions{ID: id}})
			if !errors.Is(err, boom) {
				t.Fatalf("run error = %v, want the start failure", err)
			}
			if !errors.Is(startErr, store.ErrNotFound) {
				t.Fatalf("start error = %v, want ErrNotFound", startErr)
			}
			if len(e.runc.deleted) != 1 {
				t.Fatalf("deleted = %v, want one deletion", e.runc.deleted)
			}
			e.assertNoTrace(t, id)
		})
	}
}

// assertPanics : f에서 난 패닉을 복구한 호출자를 흉내 낸다. want로 패닉이 나지 않으면 테스트가 실패한다.
func assertPanics(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		if got := recover(); got != want {
			t.Fatalf("recovered %v, want the panic %q", got, want)
		}
	}()
	f()
}

// assertUnlocked : 컨테이너 잠금과 shim 잠금을 아무도 쥐고 있지 않은지 기다리지 않고 확인한다
func (e *testEnv) assertUnlocked(t *testing.T, id string) {
	t.Helper()
	f, err := os.Open(filepath.Join(e.layout.StateDir(), id+".lock"))
	if err == nil {
		defer f.Close()
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Errorf("container lock is still held: %v", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) { // 레코드가 없으면 잠금 파일도 풀 때 지워진다
		t.Fatalf("open container lock: %v", err)
	}

	watcher, err := shim.Watch(e.layout.ShimLockPath(id))
	if err != nil {
		t.Fatalf("watch shim lock: %v", err)
	}
	defer watcher.Close()
	if alive, err := watcher.Alive(); err != nil || alive {
		t.Errorf("shim lock is still held: alive=%t, %v", alive, err)
	}
}

// 만들거나 시작하다가 패닉이 나도 잠금을 푼다. 호출자가 복구하고 계속 실행되면 같은 컨테이너에 대한 다음 요청이 영영 기다리게 되기 때문이다.
func TestRun_PanicReleasesLocks(t *testing.T) {
	const id = "aabbccddeeff"
	for _, detach := range []bool{true, false} {
		t.Run(fmt.Sprintf("unpack/detach=%t", detach), func(t *testing.T) {
			e := newTestEnv(t)
			rootfs := unpackFunc(func(string) error { panic("unpack") })
			assertPanics(t, "unpack", func() {
				_, _ = e.rt.Run(context.Background(), RunOptions{Detach: detach, CreateOptions: CreateOptions{ID: id, RootFS: rootfs}})
			})
			e.assertUnlocked(t, id)
			if t.Failed() {
				return
			}
			// 번들도 남지 않아 같은 ID를 다시 쓸 수 있다
			e.assertNoTrace(t, id)
			if _, err := e.rt.Create(context.Background(), CreateOptions{ID: id}); err != nil {
				t.Errorf("create after the panic: %v", err)
			}
		})
		t.Run(fmt.Sprintf("start/detach=%t", detach), func(t *testing.T) {
			e := newTestEnv(t)
			e.runc.onStart = func() { panic("start") }
			assertPanics(t, "start", func() {
				_, _ = e.rt.Run(context.Background(), RunOptions{Detach: detach, CreateOptions: CreateOptions{ID: id}, Stdout: &bytes.Buffer{}})
			})
			e.assertUnlocked(t, id)
			if t.Failed() {
				return
			}
			// 포그라운드면 컨테이너의 출력을 옮기던 파이프도 닫혀 있다
			if err := e.runc.write(logs.Stdout, "x"); !detach && !errors.Is(err, syscall.EPIPE) {
				t.Errorf("write to the container output = %v, want EPIPE", err)
			}
			// 만들어진 컨테이너는 남지만, 다음 요청이 기다리지 않고 정리할 수 있다
			if err := e.rt.Delete(context.Background(), id, true); err != nil {
				t.Errorf("delete after the panic: %v", err)
			}
			e.assertNoTrace(t, id)
		})
	}
}

// panickingRunc : 신호를 보내거나 지울 때 패닉이 나는 runc.RuncClient
type panickingRunc struct{ runc.RuncClient }

func (panickingRunc) Kill(context.Context, string, string) error { panic("kill") }
func (panickingRunc) Delete(context.Context, string, bool) error { panic("delete") }

// stop이나 rm을 하다가 패닉이 나도 컨테이너 잠금을 푼다
func TestEndContainer_PanicReleasesLock(t *testing.T) {
	cases := map[string]func(rt ContainerRuntime, id string){
		"kill":   func(rt ContainerRuntime, id string) { _ = rt.Stop(context.Background(), id, time.Second) },
		"delete": func(rt ContainerRuntime, id string) { _ = rt.Delete(context.Background(), id, true) },
	}
	for want, end := range cases {
		t.Run(want, func(t *testing.T) {
			e := newTestEnv(t)
			e.runc.keepRunning = true
			id := e.runDetached(t)
			impl := e.rt.(*runcRuntime)
			impl.runcClient = panickingRunc{e.runc}

			assertPanics(t, want, func() { end(e.rt, id) })
			e.assertUnlocked(t, id)
			if t.Failed() {
				return
			}
			// 다음 요청이 기다리지 않고 정리할 수 있다
			impl.runcClient = e.runc
			if err := e.rt.Delete(context.Background(), id, true); err != nil {
				t.Errorf("delete after the panic: %v", err)
			}
			e.assertNoTrace(t, id)
		})
	}
}

// 시작하지 못하면 run이 직접 치운다. 이때 자기가 쥔 잠금이 풀리기를 기다리면 안 된다.
func TestRun_ForegroundStartFailureDoesNotWaitForItself(t *testing.T) {
	for _, autoRemove := range []bool{false, true} {
		t.Run(fmt.Sprintf("rm=%t", autoRemove), func(t *testing.T) {
			e := newTestEnv(t)
			impl := e.rt.(*runcRuntime)
			impl.shimExitTimeout, impl.shimRemoveTimeout = 20*time.Millisecond, 20*time.Millisecond
			boom := errors.New("start failed")
			e.runc.startErr = boom

			res, err := e.rt.Run(context.Background(), RunOptions{CreateOptions: CreateOptions{AutoRemove: autoRemove}})
			if !errors.Is(err, boom) || strings.Contains(err.Error(), "in charge") {
				t.Fatalf("run error = %v, want only the start failure", err)
			}
			e.assertNoTrace(t, res.ID)
		})
	}
}

// logs -f: 새 출력을 이어서 보여 주다가, 컨테이너가 끝나면 마지막 출력까지 보여 주고 반환한다
func TestLogs_FollowUntilContainerEnds(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.holdOutput = true
	id := e.runDetached(t)
	_ = e.runc.write(logs.Stdout, "first\n")

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := e.rt.Logs(context.Background(), id, LogOptions{Follow: true, Stdout: pw, Stderr: pw})
		_ = pw.Close()
		done <- err
	}()
	out := bufio.NewReader(pr)
	expect := func(want string) {
		t.Helper()
		if line, err := out.ReadString('\n'); err != nil || line != want {
			t.Fatalf("next line = %q, %v; want %q", line, err, want)
		}
	}
	expect("first\n")
	_ = e.runc.write(logs.Stderr, "second\n") // 따라가는 도중에 나온 출력
	expect("second\n")

	_ = e.runc.write(logs.Stdout, "last words\n")
	e.runc.closeOutput()
	e.shimReaper.release(0)
	expect("last words\n")
	if rest, _ := io.ReadAll(out); len(rest) != 0 {
		t.Fatalf("unexpected output %q", rest)
	}
	if err := <-done; err != nil {
		t.Fatalf("logs: %v", err)
	}
}

// 로그를 출력하는 사이에 컨테이너가 마지막 출력을 남기고 끝나도 그것을 놓치지 않는다
func TestLogs_FollowDoesNotMissOutputWrittenWhilePrinting(t *testing.T) {
	e := liveShimEnv(t, nil)
	e.runc.holdOutput = true
	id := e.runDetached(t)
	_ = e.runc.write(logs.Stdout, "first\n")

	var out bytes.Buffer
	var once sync.Once
	stdout := writerFunc(func(p []byte) (int, error) {
		once.Do(func() {
			_ = e.runc.write(logs.Stdout, "last words\n")
			e.runc.closeOutput()
			e.shimReaper.release(0)
			if err := e.waitShim(t); err != nil {
				t.Errorf("shim: %v", err)
			}
		})
		return out.Write(p)
	})
	if err := e.rt.Logs(context.Background(), id, LogOptions{Follow: true, Stdout: stdout, Stderr: io.Discard}); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if out.String() != "first\nlast words\n" {
		t.Fatalf("output = %q", out.String())
	}
}

// 그만 보려고 취소하는 것은 에러가 아니다. 컨테이너는 계속 실행된다.
func TestLogs_FollowCanceled(t *testing.T) {
	e := liveShimEnv(t, nil)
	id := e.runDetached(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := e.rt.Logs(ctx, id, LogOptions{Follow: true, Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("logs: %v", err)
	}
	e.assertStored(t, id, StateRunning)
}

// 포그라운드 컨테이너의 출력은 저장하지 않는다. 빈 출력으로 얼버무리지 않고 로그가 없다고 알린다.
func TestLogs_ForegroundContainerHasNone(t *testing.T) {
	e := newTestEnv(t)
	res, err := e.rt.Run(context.Background(), RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := e.rt.Logs(context.Background(), res.ID, LogOptions{Stdout: io.Discard, Stderr: io.Discard}); !errors.Is(err, ErrNoLog) {
		t.Fatalf("logs error = %v, want ErrNoLog", err)
	}
	if err := e.rt.Logs(context.Background(), "no-such", LogOptions{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("logs error = %v, want ErrNotFound", err)
	}
}
