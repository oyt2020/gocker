package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	ctd "github.com/oyt2020/gocker/pkg/containerd"
	"github.com/oyt2020/gocker/pkg/runtime"
	"github.com/oyt2020/gocker/pkg/shim"
)

type mockRuntime struct {
	createdOpts []runtime.CreateOptions
	startedIDs  []string
	stoppedIDs  []string
	deletedIDs  []string
	runOpts     []runtime.RunOptions
	logOpts     map[string]runtime.LogOptions // 대상 → 옵션
	logsErr     error
	attachOpts  map[string]runtime.AttachOptions // 대상의 ID → 옵션
	// connected Run과 Attach가 불렸을 때, 즉 사용자의 터미널이 컨테이너에 연결된 동안 실행한다. 반환한 에러가 그대로 결과가 된다.
	connected  func(ctx context.Context, sizes <-chan runtime.TerminalSize) error
	containers []*runtime.ContainerMetadata
	startErr   error
	stopErr    error
	deleteErr  error
	createErr  error
}

func (m *mockRuntime) Create(ctx context.Context, opts runtime.CreateOptions) (*runtime.ContainerMetadata, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	m.createdOpts = append(m.createdOpts, opts)
	meta := &runtime.ContainerMetadata{
		ID:        opts.ID,
		Name:      opts.Name,
		CreatedAt: time.Now().UTC(),
		Command:   opts.Command,
		State:     runtime.StateCreated,
	}
	m.containers = append(m.containers, meta)
	return meta, nil
}

func (m *mockRuntime) Start(ctx context.Context, id string) error {
	if m.startErr != nil {
		return m.startErr
	}
	m.startedIDs = append(m.startedIDs, id)
	for _, c := range m.containers {
		if c.ID == id {
			c.State = runtime.StateRunning
			c.Pid = 1234
		}
	}
	return nil
}

func (m *mockRuntime) Run(ctx context.Context, opts runtime.RunOptions) (runtime.RunResult, error) {
	m.runOpts = append(m.runOpts, opts)
	return runtime.RunResult{ID: "c0ffee000001"}, m.connect(ctx, opts.TerminalSizes)
}

func (m *mockRuntime) Attach(ctx context.Context, target *runtime.ContainerMetadata, opts runtime.AttachOptions) (runtime.AttachResult, error) {
	if m.attachOpts == nil {
		m.attachOpts = make(map[string]runtime.AttachOptions)
	}
	m.attachOpts[target.ID] = opts
	return runtime.AttachResult{}, m.connect(ctx, opts.TerminalSizes)
}

func (m *mockRuntime) connect(ctx context.Context, sizes <-chan runtime.TerminalSize) error {
	if m.connected == nil {
		return nil
	}
	return m.connected(ctx, sizes)
}

func (m *mockRuntime) Stop(ctx context.Context, id string, timeout time.Duration) error {
	if m.stopErr != nil {
		return m.stopErr
	}
	m.stoppedIDs = append(m.stoppedIDs, id)
	for _, c := range m.containers {
		if c.ID == id {
			c.State = runtime.StateStopped
		}
	}
	return nil
}

func (m *mockRuntime) Delete(ctx context.Context, id string, force bool) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	m.deletedIDs = append(m.deletedIDs, id)
	return nil
}

func (m *mockRuntime) List(ctx context.Context, all bool) ([]*runtime.ContainerMetadata, error) {
	var res []*runtime.ContainerMetadata
	for _, c := range m.containers {
		if all || c.State == runtime.StateRunning {
			res = append(res, c)
		}
	}
	return res, nil
}

func (m *mockRuntime) Get(ctx context.Context, id string) (*runtime.ContainerMetadata, error) {
	for _, c := range m.containers {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, fmt.Errorf("container %q not found", id)
}

func (m *mockRuntime) Logs(ctx context.Context, ref string, opts runtime.LogOptions) error {
	if m.logOpts == nil {
		m.logOpts = make(map[string]runtime.LogOptions)
	}
	m.logOpts[ref] = opts
	return m.logsErr
}

func (m *mockRuntime) Shim(ctx context.Context, id string, ready func(error) error) error {
	return fmt.Errorf("the shim must not run in this test")
}

func TestDispatcher_UnknownAndHelp(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)

	// Empty args
	if err := d.Execute(context.Background(), []string{}); err != nil {
		t.Fatalf("expected nil for empty args, got %v", err)
	}

	// Help flag
	if err := d.Execute(context.Background(), []string{"--help"}); err != nil {
		t.Fatalf("expected nil for --help, got %v", err)
	}

	// Unknown command
	if err := d.Execute(context.Background(), []string{"foobar"}); err == nil {
		t.Fatalf("expected error for unknown command, got nil")
	}
}

func TestDispatcher_PsAndLifecycle(t *testing.T) {
	rt := &mockRuntime{
		containers: []*runtime.ContainerMetadata{
			{
				ID:        "c8a19d3f10be",
				Name:      "test-box",
				CreatedAt: time.Now().Add(-10 * time.Second),
				State:     runtime.StateRunning,
				Pid:       100,
				Command:   []string{"echo", "hi"},
			},
		},
	}
	d := NewDispatcher(rt, localImages(), nil)

	// gocker ps
	if err := d.Execute(context.Background(), []string{"ps"}); err != nil {
		t.Fatalf("ps failed: %v", err)
	}

	// gocker ps -q
	if err := d.Execute(context.Background(), []string{"ps", "-q"}); err != nil {
		t.Fatalf("ps -q failed: %v", err)
	}

	// gocker stop test-box (이름/ID 해석은 런타임의 책임: CLI는 입력을 그대로 넘긴다)
	if err := d.Execute(context.Background(), []string{"stop", "test-box"}); err != nil {
		t.Fatalf("stop failed: %v", err)
	}
	if len(rt.stoppedIDs) != 1 || rt.stoppedIDs[0] != "test-box" {
		t.Fatalf("expected stop target test-box, got %v", rt.stoppedIDs)
	}

	// gocker start test-box
	if err := d.Execute(context.Background(), []string{"start", "test-box"}); err != nil {
		t.Fatalf("start failed: %v", err)
	}
	if len(rt.startedIDs) != 1 || rt.startedIDs[0] != "test-box" {
		t.Fatalf("expected start target test-box, got %v", rt.startedIDs)
	}

	// gocker rm test-box
	if err := d.Execute(context.Background(), []string{"rm", "test-box"}); err != nil {
		t.Fatalf("rm failed: %v", err)
	}
	if len(rt.deletedIDs) != 1 || rt.deletedIDs[0] != "test-box" {
		t.Fatalf("expected rm target test-box, got %v", rt.deletedIDs)
	}
}

// ps는 끝난 컨테이너의 종료 코드를 보여 준다. 아직 끝나지 않았거나 알 수 없으면 "-"다.
func TestDispatcher_PsShowsExitCode(t *testing.T) {
	code := 137
	rt := &mockRuntime{containers: []*runtime.ContainerMetadata{
		{ID: "aaaaaaaaaaaa", CreatedAt: time.Now(), State: runtime.StateStopped, ExitCode: &code},
		{ID: "bbbbbbbbbbbb", CreatedAt: time.Now(), State: runtime.StateRunning, Pid: 100},
		{ID: "cccccccccccc", CreatedAt: time.Now(), State: runtime.StateStopped},
	}}
	out := captureStdout(t, func() {
		if err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), []string{"ps", "-a"}); err != nil {
			t.Errorf("ps -a: %v", err)
		}
	})
	want := map[string]string{"aaaaaaaaaaaa": "137", "bbbbbbbbbbbb": "-", "cccccccccccc": "-"}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		f := strings.Fields(line) // ID NAME STATUS PID "EXIT CODE" ...
		if f[4] != want[f[0]] {
			t.Errorf("exit code of %s = %q, want %q", f[0], f[4], want[f[0]])
		}
	}
}

// shim은 gocker가 내부에서만 쓰는 명령이다: 직접 실행하면 거부하고, 도움말에도 나오지 않는다
func TestDispatcher_ShimIsInternal(t *testing.T) {
	d := NewDispatcher(&mockRuntime{}, localImages(), nil)
	for _, args := range [][]string{{"shim"}, {"shim", "aaaaaaaaaaaa"}} {
		if err := d.Execute(context.Background(), args); !errors.Is(err, shim.ErrNotLaunched) {
			t.Errorf("%v error = %v, want ErrNotLaunched", args, err)
		}
	}
	usage := captureStdout(t, func() { _ = d.Execute(context.Background(), []string{"help"}) })
	if strings.Contains(usage, "shim") {
		t.Errorf("the shim command must stay out of the usage text")
	}
}

// CLI는 컨테이너 참조를 해석하지 않는다: 여러 대상을 순서대로 넘기고, 런타임 에러가 나면 거기서 멈춘다
func TestDispatcher_PassesTargetsThroughAndStopsOnError(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)

	if err := d.Execute(context.Background(), []string{"rm", "-f", "c8a1", "box-2", "../etc"}); err != nil {
		t.Fatalf("rm failed: %v", err)
	}
	if got := fmt.Sprint(rt.deletedIDs); got != "[c8a1 box-2 ../etc]" {
		t.Fatalf("targets must reach the runtime unmodified, got %s", got)
	}

	rt.deleteErr = fmt.Errorf("container not found")
	rt.deletedIDs = nil
	if err := d.Execute(context.Background(), []string{"rm", "a", "b"}); err == nil {
		t.Fatalf("expected runtime error to propagate")
	}
	if len(rt.deletedIDs) != 0 {
		t.Fatalf("expected no successful deletions, got %v", rt.deletedIDs)
	}
}

func TestDispatcher_CreateDelegatesIDAndImage(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)

	if err := d.Execute(context.Background(), []string{"create", "--name", "box", "alpine", "echo", "hi"}); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if len(rt.createdOpts) != 1 {
		t.Fatalf("expected 1 create call, got %d", len(rt.createdOpts))
	}
	opts := rt.createdOpts[0]
	if opts.ID != "" {
		t.Fatalf("CLI must not generate container ID, got %q", opts.ID)
	}
	if opts.Image != "alpine" || opts.RootFS == nil {
		t.Fatalf("image %q, rootfs %v: want the local alpine image", opts.Image, opts.RootFS)
	}
	if len(opts.Command) != 2 || opts.Command[0] != "echo" || opts.Command[1] != "hi" {
		t.Fatalf("unexpected command %v", opts.Command)
	}
}

func TestDispatcher_RunStdioPolicy(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)

	// detach: 출력 대상을 지정하지 않아야 한다 (런타임이 container.log로 기록)
	if err := d.Execute(context.Background(), []string{"run", "-d", "alpine", "sleep", "1"}); err != nil {
		t.Fatalf("run -d failed: %v", err)
	}
	// foreground: 현재 프로세스의 stdout/stderr로 연결해야 한다
	if err := d.Execute(context.Background(), []string{"run", "--rm", "alpine", "echo", "hi"}); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	if len(rt.runOpts) != 2 {
		t.Fatalf("expected 2 run calls, got %d", len(rt.runOpts))
	}
	detached, fg := rt.runOpts[0], rt.runOpts[1]

	if detached.ID != "" || fg.ID != "" {
		t.Fatalf("CLI must not generate container ID")
	}
	if detached.Stdout != nil || detached.Stderr != nil || detached.Stdin != nil {
		t.Fatalf("detached run must not attach stdio, got %+v", detached.CreateOptions)
	}
	if fg.Stdout == nil || fg.Stderr == nil {
		t.Fatalf("foreground run must attach stdout/stderr")
	}
	if fg.Stdin != nil {
		t.Fatalf("non-tty foreground run must not forward stdin")
	}
}

// -i: TTY가 없어도 표준 입력을 컨테이너에 연결한다. detach에서는 연결하지 않는다.
func TestDispatcher_RunInteractiveStdin(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)
	ctx := context.Background()

	if err := d.Execute(ctx, []string{"run", "-i", "--rm", "alpine", "cat"}); err != nil {
		t.Fatalf("run -i failed: %v", err)
	}
	if err := d.Execute(ctx, []string{"run", "-d", "-i", "alpine", "cat"}); err != nil {
		t.Fatalf("run -d -i failed: %v", err)
	}
	if len(rt.runOpts) != 2 {
		t.Fatalf("expected 2 run calls, got %d", len(rt.runOpts))
	}
	interactive, detached := rt.runOpts[0], rt.runOpts[1]

	if interactive.Stdin != os.Stdin {
		t.Fatalf("run -i must forward the process stdin, got %v", interactive.Stdin)
	}
	if interactive.Terminal {
		t.Fatalf("run -i must not allocate a terminal")
	}
	if detached.Stdin != nil {
		t.Fatalf("detached run must not forward stdin even with -i")
	}
}

// --rm은 포그라운드와 백그라운드에서 모두 런타임에 전달된다
func TestDispatcher_RunPassesAutoRemove(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)

	_ = captureStdout(t, func() {
		for _, args := range [][]string{{"run", "--rm"}, {"run", "-d", "--rm"}, {"run", "-d"}} {
			if err := d.Execute(context.Background(), append(args, "alpine", "sleep", "1")); err != nil {
				t.Errorf("%v: %v", args, err)
			}
		}
	})
	var got []bool
	for _, o := range rt.runOpts {
		got = append(got, o.AutoRemove)
	}
	if fmt.Sprint(got) != "[true true false]" {
		t.Fatalf("auto remove = %v", got)
	}
}

func TestDispatcher_Logs(t *testing.T) {
	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)
	for _, args := range [][]string{{"logs", "plain"}, {"logs", "-f", "-t", "short"}, {"logs", "--follow", "--timestamps", "long"}} {
		if err := d.Execute(context.Background(), args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	for target, want := range map[string]bool{"plain": false, "short": true, "long": true} {
		o := rt.logOpts[target]
		if o.Follow != want || o.Timestamps != want || o.Stdout != os.Stdout || o.Stderr != os.Stderr {
			t.Errorf("%s: %+v", target, o)
		}
	}

	rt.logOpts = nil
	for _, args := range [][]string{{"logs"}, {"logs", "a", "b"}} {
		if err := d.Execute(context.Background(), args); err == nil || len(rt.logOpts) != 0 {
			t.Errorf("%v must be rejected before reaching the runtime, err=%v", args, err)
		}
	}

	// 로그가 없는 이유를 알려 준다
	rt.logsErr = fmt.Errorf("container: %w", runtime.ErrNoLog)
	if err := d.Execute(context.Background(), []string{"logs", "fg"}); err == nil || !strings.Contains(err.Error(), "포그라운드") {
		t.Errorf("logs of a foreground container: %v", err)
	}
}

func TestDispatcher_ContainerdSupplierLazy(t *testing.T) {
	rt := &mockRuntime{}
	supplierCalled := false
	supplier := func() (*ctd.Client, error) {
		supplierCalled = true
		return nil, fmt.Errorf("mock error")
	}

	d := NewDispatcher(rt, &mockImages{}, supplier)

	// Running ps shouldn't call containerd supplier!
	if err := d.Execute(context.Background(), []string{"ps"}); err != nil {
		t.Fatalf("ps failed: %v", err)
	}
	if supplierCalled {
		t.Fatalf("expected supplier not called for ps command")
	}

	// 이미지 명령도 containerd 없이 동작해야 한다
	for _, args := range [][]string{{"pull", "alpine"}, {"images"}, {"rmi", "alpine"}} {
		if err := d.Execute(context.Background(), args); err != nil {
			t.Fatalf("%v failed: %v", args, err)
		}
		if supplierCalled {
			t.Fatalf("expected supplier not called for %v", args)
		}
	}

	// Running version should trigger supplier
	_ = d.Execute(context.Background(), []string{"version"})
	if !supplierCalled {
		t.Fatalf("expected supplier called for version command")
	}
}

// -h는 요청한 도움말을 출력한 것이므로 실패가 아니다. 잘못된 플래그는 여전히 실패다.
func TestDispatcher_HelpIsNotAnError(t *testing.T) {
	d := NewDispatcher(&mockRuntime{}, &mockImages{}, nil)
	for _, cmd := range []string{"create", "start", "run", "stop", "ps", "logs", "attach", "rm", "pull", "images", "rmi", "exec"} {
		out := captureStdout(t, func() {
			if err := d.Execute(context.Background(), []string{cmd, "-h"}); err != nil {
				t.Errorf("%s -h: %v", cmd, err)
			}
		})
		if !strings.Contains(out, "Usage: gocker "+cmd) {
			t.Errorf("%s -h should print its usage, got %q", cmd, out)
		}
		_ = captureStdout(t, func() {
			if err := d.Execute(context.Background(), []string{cmd, "--no-such-flag"}); err == nil {
				t.Errorf("%s: an unknown flag should fail", cmd)
			}
		})
	}
}
