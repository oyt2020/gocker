package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/oyt2020/gocker/pkg/attach"
	"github.com/oyt2020/gocker/pkg/bundle"
	"github.com/oyt2020/gocker/pkg/oci"
	"github.com/oyt2020/gocker/pkg/reaper"
	"github.com/oyt2020/gocker/pkg/runc"
	"github.com/oyt2020/gocker/pkg/shim"
	"github.com/oyt2020/gocker/pkg/store"
	"github.com/oyt2020/gocker/pkg/util"
)

// ErrNameInUse 같은 이름을 가진 컨테이너가 이미 존재한다 (이름은 컨테이너 사이에서 유일해야 한다)
var ErrNameInUse = errors.New("container name already in use")

// RootFSSource 컨테이너의 루트 파일 시스템을 만드는 방법 (CLI가 bundle 패키지를 직접 알지 않도록 별칭으로 내보낸다)
type RootFSSource = bundle.RootFSSource

// CreateOptions Create 옵션
type CreateOptions struct {
	ID         string       // 비어 있으면 런타임이 생성한다
	Name       string       // 비어 있지 않으면 다른 컨테이너와 겹칠 수 없다 (ErrNameInUse)
	Image      string       // 레코드에 남길 이미지 이름 (로컬 아카이브면 그 경로)
	RootFS     RootFSSource // 루트 파일 시스템을 만드는 방법
	Command    []string     // 이미지의 Entrypoint까지 합친 전체 명령
	Env        []string     // 비어 있는 기본 변수(PATH, TERM)는 런타임이 채운다
	WorkingDir string       // 비어 있으면 /. 없는 디렉터리면 runc가 만든다
	StopSignal string       // 중지할 때 먼저 보낼 신호. 비어 있으면 SIGTERM
	Terminal   bool
	Hostname   string
	AutoRemove bool // 컨테이너가 끝나면 삭제한다 (--rm). 컨테이너를 맡은 프로세스(포그라운드 run 또는 shim)가 지운다
}

// ContainerRuntime 컨테이너 라이프사이클 관리 인터페이스 (CLI에 대한 API 경계)
// 터미널 제어(raw 모드 등)는 호출자(CLI)의 책임이며, 런타임은 주입받은 스트림만 사용한다.
// ref는 컨테이너 참조(전체 ID / ID 접두어 / 이름)이며, 전체 ID로의 해석은 런타임이 한다 (resolve.go).
type ContainerRuntime interface {
	Create(ctx context.Context, opts CreateOptions) (*ContainerMetadata, error)
	Start(ctx context.Context, ref string) error
	Run(ctx context.Context, opts RunOptions) (RunResult, error)
	Stop(ctx context.Context, ref string, timeout time.Duration) error
	Delete(ctx context.Context, ref string, force bool) error
	List(ctx context.Context, all bool) ([]*ContainerMetadata, error)
	Get(ctx context.Context, ref string) (*ContainerMetadata, error)
	Logs(ctx context.Context, ref string, opts LogOptions) error
	Attach(ctx context.Context, target *ContainerMetadata, opts AttachOptions) (AttachResult, error)
	// Shim : 백그라운드 컨테이너를 맡는 shim 프로세스의 본체 (shim.go). 사용자가 부르는 기능이 아니다.
	Shim(ctx context.Context, id string, ready func(error) error) error
}

type runcRuntime struct {
	bundleMgr   bundle.BundleManager
	specBuilder oci.SpecBuilder
	runcClient  runc.RuncClient
	store       store.ContainerStore
	reaper      reaper.Reaper
	shims       shim.Launcher

	stopPollInterval  time.Duration // stop에서 종료 여부를 확인하는 주기
	killWaitTimeout   time.Duration // SIGKILL 이후 프로세스가 실제로 사라지기를 기다리는 최대 시간
	cancelStopTimeout time.Duration // 포그라운드 실행이 취소되었을 때 SIGTERM 이후 종료를 기다리는 시간
	shimStopTimeout   time.Duration // shim이 종료 요청을 받았을 때 SIGTERM 이후 컨테이너의 종료를 기다리는 시간
	shimExitTimeout   time.Duration // 컨테이너가 끝난 뒤, 맡은 프로세스(shim 또는 포그라운드 run)가 종료 코드를 기록하고 할 일을 마치기를 기다리는 최대 시간
	shimRemoveTimeout time.Duration // 맡은 프로세스가 컨테이너를 지우는 일까지 할 때(AutoRemove) 기다리는 최대 시간
}

// NewContainerRuntime : ContainerRuntime 생성 (nil 인자는 기본 구현 사용)
func NewContainerRuntime(bm bundle.BundleManager, sb oci.SpecBuilder, rc runc.RuncClient, st store.ContainerStore, rp reaper.Reaper, sl shim.Launcher) ContainerRuntime {
	if bm == nil {
		bm = bundle.NewBundleManager(nil)
	}
	if sb == nil {
		sb = oci.NewSpecBuilder()
	}
	if rc == nil {
		rc = runc.NewRuncClient("")
	}
	if st == nil {
		st = store.NewFileStore(bm.Layout().StateDir())
	}
	if rp == nil {
		rp = reaper.New()
	}
	if sl == nil {
		sl = shim.New()
	}
	return &runcRuntime{
		bundleMgr:   bm,
		specBuilder: sb,
		runcClient:  rc,
		store:       st,
		reaper:      rp,
		shims:       sl,

		stopPollInterval:  defaultStopPollInterval,
		killWaitTimeout:   defaultKillWaitTimeout,
		cancelStopTimeout: defaultCancelStopTimeout,
		shimStopTimeout:   defaultStopTimeout,
		shimExitTimeout:   defaultShimExitTimeout,
		shimRemoveTimeout: defaultShimRemoveTimeout,
	}
}

// ensureID : ID가 비어 있으면 새로 생성한다 (ID 생성은 런타임의 책임)
func ensureID(id string) (string, error) {
	if id != "" {
		return id, nil
	}
	newID, err := util.GenerateID()
	if err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return newID, nil
}

// newMetadata : CREATED 상태의 메타데이터 생성
func newMetadata(id string, opts CreateOptions, bundlePath string) *ContainerMetadata {
	return &ContainerMetadata{
		ID:         id,
		Name:       opts.Name,
		CreatedAt:  time.Now().UTC(),
		Image:      opts.Image,
		Command:    opts.Command,
		BundlePath: bundlePath,
		Terminal:   opts.Terminal,
		State:      StateCreated,
		StopSignal: opts.StopSignal,
		AutoRemove: opts.AutoRemove,
	}
}

// Create : 컨테이너를 만들고 shim에 맡긴다. 컨테이너는 gocker보다 오래 살고, 출력은 container.log로 간다.
func (r *runcRuntime) Create(ctx context.Context, opts CreateOptions) (*ContainerMetadata, error) {
	id, err := ensureID(opts.ID)
	if err != nil {
		return nil, err
	}
	opts.ID = id

	unlock, err := r.store.Lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return r.createLocked(ctx, opts, r.launchShim(ctx, id))
}

// launchShim : shim을 띄워 컨테이너를 만들고 맡게 한다 (createLocked의 launch)
func (r *runcRuntime) launchShim(ctx context.Context, id string) func() error {
	return func() error {
		return r.shims.Launch(ctx, id, r.bundleMgr.Layout().ShimLogPath(id))
	}
}

// createLocked : 컨테이너를 CREATED 상태까지 만든다. opts.ID는 이미 할당되어 있어야 하고, 호출자가 그 컨테이너의 잠금을 쥐고 있어야 한다.
//
// 마지막 단계인 `runc create`는 launch가 실행한다. 실행한 프로세스가 컨테이너의 부모가 되어 종료 코드를 받으므로,
// 포그라운드 run은 gocker가 직접 하고(createForeground) 나머지는 shim에 맡긴다(launchShim).
//
// 순서는 "레코드 → 번들 → runc" 이고 롤백은 그 역순이다. 레코드를 가장 먼저 쓰기 때문에 도중에 프로세스가
// 죽어도 컨테이너가 목록에 보이고 rm으로 정리할 수 있다 (Delete는 없는 번들/runc 컨테이너를 허용한다).
// 전체 과정은 컨테이너 잠금으로 보호되므로, 만들어지는 중인 컨테이너에 대한 start/stop/rm은 호출자가 잠금을 풀 때까지 대기한다.
//
// 롤백 자체가 실패하면 그 에러도 함께 반환한다. 이때 롤백은 실패한 지점에서 멈추므로 레코드가 남고,
// 남은 리소스는 rm으로 다시 정리할 수 있다.
func (r *runcRuntime) createLocked(ctx context.Context, opts CreateOptions, launch func() error) (meta *ContainerMetadata, err error) {
	id := opts.ID

	if _, err := r.store.Get(id); err == nil {
		return nil, fmt.Errorf("container %q already exists", id)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	rollback := NewRollbackTracker()
	defer func() {
		// 성공 경로에서는 Commit으로 비워져 있어 아무것도 실행되지 않는다
		if rbErr := rollback.Rollback(); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("container %s is left behind, remove it with 'gocker rm': %w", id, rbErr))
		}
	}()

	// 1. 메타데이터 레코드 저장 (컨테이너의 존재와 이름을 선언)
	meta = newMetadata(id, opts, r.bundleMgr.Layout().BundleDir(id))
	if err := r.reserve(meta); err != nil {
		return nil, err
	}
	rollback.Add(func() error {
		return r.store.Delete(id)
	})

	// 2. 번들 디렉터리 생성 및 rootfs 해제
	b, err := r.bundleMgr.Create(ctx, id, opts.RootFS)
	if err != nil {
		return nil, fmt.Errorf("create bundle: %w", err)
	}
	rollback.Add(func() error {
		return r.bundleMgr.Delete(id)
	})

	// 3. OCI config.json 생성 및 저장
	spec, err := r.specBuilder.Build(oci.SpecOptions{
		Args:     opts.Command,
		Env:      opts.Env,
		Cwd:      opts.WorkingDir,
		Terminal: opts.Terminal,
		Hostname: opts.Hostname,
		RootFS:   bundle.RootFSDirName,
	})
	if err != nil {
		return nil, fmt.Errorf("build oci spec: %w", err)
	}
	if err := r.specBuilder.SaveToFile(spec, b.ConfigPath); err != nil {
		return nil, fmt.Errorf("save config.json: %w", err)
	}

	// 4. runc 컨테이너 생성. 도중에 중단되면 만들다 만 컨테이너가 남을 수 있으므로 롤백은 실행하기 전에 등록한다.
	rollback.Add(func() error {
		return r.deleteRunc(context.Background(), id, true)
	})
	if err := launch(); err != nil {
		return nil, err
	}

	// Success: 롤백 함수 제거
	rollback.Commit()
	return meta, nil
}

// processIO 컨테이너 프로세스의 표준 입출력
type processIO struct {
	// terminal PTY를 할당한다. 이때 출력은 stderr까지 모두 stdout으로 나오고, 입력은 containerProcess.terminal에 쓴다.
	terminal bool
	stdin    *os.File // nil이면 /dev/null
	// stdout / stderr nil이면 버린다. *os.File이면 컨테이너에 직접 연결하고(PTY가 없을 때), 그 밖의 Writer면 파이프로 받아 옮긴다.
	stdout io.Writer
	stderr io.Writer
}

// containerProcess 만들어진 컨테이너의 init 프로세스. 이것을 만든 gocker 프로세스(포그라운드 run 또는 shim)가 끝까지 맡는다.
type containerProcess struct {
	pid      int
	terminal attach.Terminal // 가상 터미널. 없으면 nil
	outputs  []*outputCopier // 이 프로세스가 옮기는 출력 (PTY 하나, 또는 표준 출력과 표준 에러의 파이프 둘)
}

// closeOutput : 컨테이너가 남긴 출력을 마저 옮기고, 출력이 나오던 PTY나 파이프를 닫는다. 컨테이너가 끝난 뒤에 부른다.
// 여러 번 불러도 된다. 옮기지 못한 출력이 있었으면 그 원인을 반환한다.
func (p containerProcess) closeOutput() error {
	var errs []error
	for _, output := range p.outputs {
		errs = append(errs, output.close())
	}
	return errors.Join(errs...)
}

// runcCreate : 준비된 번들로 `runc create`를 실행한다. 이 함수를 부른 프로세스가 컨테이너의 부모가 되려면
// 먼저 reaper.Adopt를 불러야 한다.
//
// 실패해도 runc 컨테이너가 남아 있을 수 있다 (master를 받지 못한 경우 등). 치우는 것은 createLocked의 롤백이 맡는다.
func (r *runcRuntime) runcCreate(ctx context.Context, id string, pio processIO) (proc containerProcess, err error) {
	defer func() {
		if err == nil {
			return
		}
		// 만들지 못한 컨테이너에는 기다릴 출력이 없으므로 closeOutput을 쓰지 않고 바로 닫는다.
		// 도중에 중단된 runc의 자식이 파이프를 잠시 쥐고 있을 수 있어, 출력의 끝을 기다리면 취소가 그만큼 늦어진다.
		for _, output := range proc.outputs {
			_ = output.src.Close()
		}
	}()
	layout := r.bundleMgr.Layout()

	ioOpts := &runc.IOOption{RuncLogPath: layout.RuncLogPath(id)}
	var console runc.Console
	if pio.terminal {
		// Terminal (PTY) mode: master fd 수신 절차는 runc 계층(Console)이 맡는다.
		// Close는 어떤 반환 경로에서든 안전하며, 넘겨받지 못한 master가 있으면 함께 회수한다.
		console, err = r.runcClient.NewConsole()
		if err != nil {
			return proc, fmt.Errorf("create console: %w", err)
		}
		defer console.Close()
		ioOpts.ConsoleSocket = console.Path()
	} else {
		// Non-terminal mode: 파일은 fd를 컨테이너에 그대로 물려준다. 복사하는 고루틴이 없으므로 입력의 끝(EOF)도 자연스럽게 전달된다.
		// nil *os.File을 인터페이스에 그대로 넣으면 "nil이 아닌 인터페이스"가 되므로 반드시 nil 검사 후 대입한다.
		if pio.stdin != nil {
			ioOpts.Stdin = pio.stdin
		}
		// 컨테이너에 넘긴 파이프의 쓰는 쪽은 반환할 때 닫는다. 컨테이너만 쥐고 있어야 컨테이너가 끝났을 때 출력의 끝(EOF)이 온다.
		var passed []*os.File
		defer func() {
			for _, f := range passed {
				_ = f.Close()
			}
		}()
		connect := func(dst io.Writer) (io.Writer, error) {
			if _, isFile := dst.(*os.File); isFile || dst == nil {
				return dst, nil
			}
			// os/exec에 Writer를 그대로 넘기면 `runc create`가 컨테이너의 출력이 끝날 때까지 반환하지 않으므로 파이프를 직접 만든다
			src, containerEnd, err := os.Pipe()
			if err != nil {
				return nil, fmt.Errorf("create output pipe: %w", err)
			}
			passed = append(passed, containerEnd)
			proc.outputs = append(proc.outputs, copyOutput(src, dst))
			return containerEnd, nil
		}
		if ioOpts.Stdout, err = connect(pio.stdout); err != nil {
			return proc, err
		}
		if ioOpts.Stderr, err = connect(pio.stderr); err != nil {
			return proc, err
		}
	}

	if err := r.runcClient.Create(ctx, id, layout.BundleDir(id), layout.PidFilePath(id), ioOpts); err != nil {
		return proc, fmt.Errorf("runc create: %w", err)
	}
	// 종료를 기다릴 PID는 지금 읽어 둔다. create가 끝나면 다른 gocker가 번들을 지울 수 있다.
	if proc.pid, err = r.initPid(id); err != nil {
		return proc, fmt.Errorf("find container process: %w", err)
	}

	// terminal 모드: runc가 보낸 PTY master를 받아 출력을 옮기기 시작한다
	if console != nil {
		master, err := console.WaitMaster(ctx)
		if err != nil {
			return proc, fmt.Errorf("receive pty master: %w", err)
		}
		proc.terminal = ptyMaster{master}
		proc.outputs = append(proc.outputs, copyOutput(master, pio.stdout))
	}
	return proc, nil
}

// deleteRunc : runc 컨테이너를 삭제한다. 이미 없는 것은 정상으로 본다.
func (r *runcRuntime) deleteRunc(ctx context.Context, id string, force bool) error {
	if err := r.runcClient.Delete(ctx, id, force); err != nil && !errors.Is(err, runc.ErrNotFound) {
		return fmt.Errorf("delete runc container: %w", err)
	}
	return nil
}

// reserve : 새 컨테이너의 레코드를 기록한다.
//
// 이름이 있으면 다른 컨테이너가 이미 쓰고 있는지 확인하고, 쓰고 있으면 ErrNameInUse를 반환한다.
// "중복 검사 → 기록"은 저장소 전역 잠금으로 묶여 있어, 동시에 실행된 다른 gocker 프로세스가 같은 이름을 차지할 수 없다.
// 잠금은 기록 직후 풀리므로 이후의 느린 단계(rootfs 압축 해제, runc create)가 다른 컨테이너의 생성을 막지 않는다.
// 이름은 레코드와 함께 사라지므로, 컨테이너를 삭제하면 그 이름을 다시 쓸 수 있다.
func (r *runcRuntime) reserve(meta *ContainerMetadata) error {
	if meta.Name != "" {
		unlock, err := r.store.LockNames()
		if err != nil {
			return err
		}
		defer unlock()

		existing, err := r.store.List()
		if err != nil {
			return fmt.Errorf("list containers: %w", err)
		}
		for _, other := range existing {
			if other.Name == meta.Name {
				return fmt.Errorf("container name %q is already in use by container %s: %w", meta.Name, other.ID, ErrNameInUse)
			}
		}
	}

	if err := r.store.Put(meta); err != nil {
		return fmt.Errorf("save container metadata: %w", err)
	}
	return nil
}

// start : `runc start` 명령어 실행
func (r *runcRuntime) start(ctx context.Context, id string) error {
	unlock, err := r.store.Lock(id)
	if err != nil {
		return err
	}
	defer unlock()
	return r.startLocked(ctx, id)
}

func (r *runcRuntime) startLocked(ctx context.Context, id string) error {
	meta, err := r.get(ctx, id)
	if err != nil {
		return fmt.Errorf("get metadata: %w", err)
	}

	if meta.State == StateRunning {
		return fmt.Errorf("container %q is already running", id)
	}
	if !meta.State.CanTransitionTo(StateRunning) {
		return fmt.Errorf("container %q cannot be started from %s state", id, meta.State)
	}

	// 곧바로 끝나는 컨테이너에서도 시작 시각이 종료 시각보다 늦지 않도록 runc start 전에 잰다
	startedAt := time.Now().UTC()
	if err := r.runcClient.Start(ctx, id); err != nil {
		return fmt.Errorf("runc start: %w", err)
	}

	// 컨테이너 메인 프로세스 PID 가져오기 (읽지 못해도 시작은 성공이며, 조회 시 runc 관측 값으로 채워진다)
	pid, _ := r.initPid(id)

	if err := meta.TransitionTo(StateRunning); err != nil {
		return err
	}
	meta.Pid = pid
	meta.StartedAt = startedAt
	return r.store.Put(meta)
}

// initPid : `runc create`가 pid 파일에 기록한 컨테이너 init 프로세스의 (호스트 기준) PID를 읽는다
func (r *runcRuntime) initPid(id string) (int, error) {
	path := r.bundleMgr.Layout().PidFilePath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read pid file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid pid file %s: %q", path, strings.TrimSpace(string(data)))
	}
	return pid, nil
}

// remove : 컨테이너에 딸린 리소스를 "runc → 번들 → 레코드" 순서로 제거한다.
// 레코드를 마지막에 지우므로 도중에 실패하거나 중단되어도 컨테이너가 목록에 남아 다시 rm할 수 있다.
// 그래서 이미 없는 runc 컨테이너 / 번들은 에러가 아니다 (생성 도중 중단된 컨테이너도 같은 경로로 정리된다).
//
// 반대로 어느 단계든 "없어서"가 아닌 이유로 실패하면 거기서 멈추고 에러를 반환한다. 치우지 못한 리소스를 두고
// 다음 단계로 넘어가면, 살아 있는 runc 컨테이너를 가리키던 번들과 레코드가 사라져 다시 정리할 수 없게 된다.
//
// 컨테이너를 맡은 프로세스(shim 또는 포그라운드 run)가 있으면 할 일을 마칠 때까지 기다린다 (endContainer).
func (r *runcRuntime) remove(ctx context.Context, id string, force bool) error {
	return r.endContainer(ctx, id, func() error { return r.removeLocked(ctx, id, force) })
}

// removeOwn : 이 프로세스가 맡은 컨테이너를 지운다. remove를 쓰면 맡은 프로세스, 즉 자기 자신을 기다리게 되므로 지우는 부분만 실행한다.
func (r *runcRuntime) removeOwn(ctx context.Context, id string, force bool) error {
	unlock, err := r.store.Lock(id)
	if err != nil {
		return err
	}
	defer unlock()
	return r.removeLocked(ctx, id, force)
}

func (r *runcRuntime) removeLocked(ctx context.Context, id string, force bool) error {
	meta, err := r.get(ctx, id)
	if err != nil {
		return fmt.Errorf("get container %q: %w", id, err)
	}

	if meta.State == StateRunning && !force {
		return fmt.Errorf("container %q is running, use -f to force remove", id)
	}

	// runc 리소스 제거 (이미 없는 것만 정상으로 본다)
	if err := r.deleteRunc(ctx, id, force); err != nil {
		return err
	}

	// 번들 디렉터리 제거
	if err := r.bundleMgr.Delete(id); err != nil {
		return fmt.Errorf("delete bundle: %w", err)
	}

	// 메타데이터 레코드 제거 (이 시점부터 컨테이너는 존재하지 않는다)
	return r.store.Delete(id)
}

// get : 저장된 메타데이터에 runc에서 관측한 실제 상태를 반영하여 반환한다.
// 읽기 전용이다: 관측 결과는 반환값에만 반영되고 저장하지 않는다 (저장은 상태를 바꾸는 명령의 책임).
func (r *runcRuntime) get(ctx context.Context, id string) (*ContainerMetadata, error) {
	meta, err := r.store.Get(id)
	if err != nil {
		return nil, err
	}
	r.observe(ctx, meta)
	return meta, nil
}

// observe : runc 상태를 조회해 메타데이터에 반영한다 (조회 실패 또는 created/creating 등은 저장된 상태 유지)
//
// 예외: 저장된 상태는 RUNNING인데 runc가 그 컨테이너를 아예 모르면(runc.ErrNotFound) STOPPED로 본다.
// 재부팅으로 runc 상태 디렉터리(/run/runc, tmpfs)가 비워지면 프로세스는 이미 없는데 레코드만 RUNNING으로 남는다.
// 이것을 그대로 믿으면 죽은 컨테이너가 계속 실행 중으로 보이고 rm이 -f를 요구하게 된다.
// CREATED에는 적용하지 않는다: 생성 중에는 레코드가 runc 컨테이너보다 먼저 만들어지므로 "runc가 모름"이 정상이다.
func (r *runcRuntime) observe(ctx context.Context, meta *ContainerMetadata) {
	state, err := r.runcClient.State(ctx, meta.ID)
	if err != nil {
		if errors.Is(err, runc.ErrNotFound) && meta.State == StateRunning {
			meta.ApplyObserved(StateStopped, 0)
		}
		return
	}
	switch state.Status {
	case runc.StatusRunning:
		meta.ApplyObserved(StateRunning, state.Pid)
	case runc.StatusStopped:
		meta.ApplyObserved(StateStopped, 0)
	}
}

// List : 저장소의 모든 컨테이너에 runc 관측 상태를 반영하여 반환한다 (all이 false면 실행 중인 것만)
func (r *runcRuntime) List(ctx context.Context, all bool) ([]*ContainerMetadata, error) {
	metas, err := r.store.List()
	if err != nil {
		return nil, err
	}

	var list []*ContainerMetadata
	for _, meta := range metas {
		r.observe(ctx, meta)
		if all || meta.State == StateRunning {
			list = append(list, meta)
		}
	}
	return list, nil
}
