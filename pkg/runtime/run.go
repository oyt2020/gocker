package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/moby/sys/signal"

	"github.com/oyt2020/gocker/pkg/reaper"
	"github.com/oyt2020/gocker/pkg/shim"
	"github.com/oyt2020/gocker/pkg/store"
)

// ErrStdinNotFile 가상 터미널 없이 표준 입력을 연결하려면 *os.File이어야 한다.
// 파일이 아닌 Reader는 os/exec가 파이프와 복사 고루틴으로 중계하는데, 그러면 `runc create`가 입력이 끝날 때까지 반환하지 않는다.
var ErrStdinNotFile = errors.New("stdin must be an *os.File when no terminal is allocated")

// RunOptions Run 옵션
type RunOptions struct {
	CreateOptions
	Detach bool

	// 아래는 포그라운드 실행에서만 쓴다. detach된 컨테이너는 gocker보다 오래 살기 때문에 gocker의 입출력에 연결하지 않는다.
	// 그 입출력은 shim이 맡고, 나중에 Attach로 붙을 수 있다.

	// Stdin 컨테이너에 전달할 입력 (nil이면 전달하지 않고, 컨테이너의 stdin은 /dev/null이 된다)
	//   - terminal 모드   : PTY master로 복사한다
	//   - terminal 아님   : 컨테이너 프로세스의 stdin에 직접 연결한다. *os.File이어야 한다 (ErrStdinNotFile)
	Stdin io.Reader
	// Stdout / Stderr 컨테이너의 출력 대상. terminal 모드에서는 둘이 합쳐져 Stdout으로만 나온다. nil이면 버린다.
	// terminal 모드가 아닐 때 *os.File이면 컨테이너에 직접 연결하고, 그 밖의 Writer면 파이프로 받아 옮긴다.
	Stdout io.Writer
	Stderr io.Writer
	// TerminalSizes 사용자 터미널의 크기. terminal 모드에서 컨테이너의 가상 터미널을 여기에 맞춘다. 없으면 nil이다.
	// 지금 크기가 들어 있어야 하고, 바뀔 때마다 새 크기를 넣는다.
	TerminalSizes <-chan TerminalSize
}

// RunResult Run 결과
type RunResult struct {
	ID string // 할당된 컨테이너 ID
	// ExitCode 포그라운드 실행이면 컨테이너 프로세스의 종료 코드 (시그널로 죽었으면 128+시그널 번호).
	// detach면 0, 종료 코드를 얻지 못하고 실패하면 -1이다.
	ExitCode int
}

// defaultCancelStopTimeout 포그라운드 실행이 취소되었을 때 SIGTERM 이후 종료를 기다리는 기본 시간.
// 사용자가 Ctrl+C를 누르고 기다리는 상황이므로 stop의 기본 타임아웃(10초)보다 짧게 잡는다.
const defaultCancelStopTimeout = 2 * time.Second

// Run : `runc create` + `runc start` 를 동시에 수행
//
// 포그라운드(detach가 아님)에서는 컨테이너가 끝날 때까지 기다려 종료 코드를 반환한다. 이를 위해 gocker가
// child subreaper가 되어 컨테이너 init 프로세스를 입양하고 직접 wait한다 (pkg/reaper 참고).
// detach에서는 gocker가 컨테이너보다 먼저 끝나므로 같은 일을 shim이 맡아 종료 코드를 레코드에 남긴다 (Create, shim.go).
//
// 포그라운드 실행 중 ctx가 취소되면 컨테이너를 종료 신호(기본 SIGTERM) → (대기) → SIGKILL 순으로 끝낸 뒤 그 종료 코드를 반환한다
// (waitForExit 참고). 컨테이너를 남겨 둔 채 반환하지 않는다.
//
// 정리(--rm, 시작 실패 후 삭제)가 실패하면 그 에러도 함께 반환한다.
func (r *runcRuntime) Run(ctx context.Context, opts RunOptions) (result RunResult, err error) {
	// 포그라운드 + 가상 터미널 X 에서 컨테이너에 직접 연결할 표준 입력 (아무것도 만들기 전에 검증한다)
	var stdin *os.File
	if !opts.Detach && !opts.Terminal && opts.Stdin != nil {
		f, ok := opts.Stdin.(*os.File)
		if !ok {
			return RunResult{ExitCode: -1}, ErrStdinNotFile
		}
		stdin = f
	}

	id, err := ensureID(opts.ID)
	if err != nil {
		return RunResult{ExitCode: -1}, err
	}
	opts.ID = id
	// ID는 생성 단계 이전에 할당되므로 실패 시에도 채워질 수 있다 (해당 컨테이너는 롤백으로 정리됨)
	result = RunResult{ID: id, ExitCode: -1}

	if !opts.Detach {
		// 입양은 부모(runc create)가 죽는 시점에 결정되므로 반드시 runc create 이전에 subreaper가 되어야 한다
		if err := r.reaper.Adopt(); err != nil {
			return result, fmt.Errorf("become child subreaper: %w", err)
		}
	}

	var fg foreground // createAndStart가 채운다

	// 반환할 때 등록과 반대 순서로 실행된다: 컨테이너를 지우고(--rm. 시작한 뒤에 등록한다), 잠금을 풀고, 남은 출력을 옮긴다. 패닉이 나도 실행된다.
	//   - 잠금이 풀리면 기다리던 stop과 rm이 반환한다 (endContainer). 그래서 지운 다음에 푼다.
	//   - 출력은 맨 뒤에 옮긴다. 받는 쪽이 느리면(예: `| less`) 오래 걸릴 수 있는데, stop과 rm까지 기다리게 할 이유가 없다.
	//     그래도 반환하기 전에는 모두 옮긴다. 그래서 호출자가 곧바로 자기 터미널의 raw 모드를 풀어도 컨테이너의 출력이 섞이지 않는다.
	defer func() {
		if cErr := fg.proc.closeOutput(); cErr != nil {
			err = errors.Join(err, cErr)
		}
	}()
	defer func() {
		if fg.release != nil {
			fg.release()
		}
	}()

	if err := r.createAndStart(ctx, opts, stdin, &fg); err != nil {
		return result, err
	}

	if opts.Detach {
		result.ExitCode = 0
		return result, nil
	}

	// --rm은 여기서 등록한다. 생성이 실패하면(예: 이미 있는 ID) 이 ID의 컨테이너는 Run이 만든 것이 아닐 수 있다.
	// Run이 만든 것은 생성이나 시작에 실패하면 createAndStart가 정리한다. detach면 컨테이너가 끝날 때 shim이 지운다.
	if opts.AutoRemove {
		defer func() {
			if cErr := r.cleanup(fg.meta); cErr != nil {
				err = errors.Join(err, cErr)
			}
		}()
	}

	exit := r.waitForExit(ctx, id, fg.proc.pid, r.cancelStopTimeout)
	if exit.err != nil {
		return result, exit.err
	}
	result.ExitCode = exit.code
	return result, r.recordExit(fg.meta, exit)
}

// foreground 포그라운드 run이 직접 맡은 컨테이너. detach면 shim이 맡으므로 비어 있다.
//
// Run이 값을 가지고 있고, createForeground가 잠금은 잡자마자, 컨테이너는 만들자마자 채운다. 반환값으로 돌려주면
// 시작하다가 패닉이 났을 때 Run의 defer가 받지 못해, 쥐고 있던 잠금이 풀리지 않는다.
type foreground struct {
	meta    *ContainerMetadata // 만든 컨테이너의 레코드. 생성에 실패했으면 nil
	proc    containerProcess
	release func() // 컨테이너를 맡고 있다는 표시인 잠금(shim.lock)을 푼다. 아직 쥐지 않았으면 nil
}

// createAndStart : 컨테이너를 만들고 시작한다. 실패하면 만든 것을 정리하고 반환한다. 포그라운드면 맡은 컨테이너를 fg에 채운다.
//
// 반환할 때는 컨테이너 잠금이 풀려 있다. 컨테이너를 맡은 프로세스가 종료 코드를 기록하려면 이 잠금이 필요하기 때문이다.
func (r *runcRuntime) createAndStart(ctx context.Context, opts RunOptions, stdin *os.File, fg *foreground) error {
	waitShim, err := r.createAndStartInLock(ctx, opts, stdin, fg)
	if waitShim != nil {
		if wErr := waitShim(context.Background()); wErr != nil {
			err = errors.Join(err, cleanupError(opts.ID, wErr))
		}
	}
	return err
}

// createAndStartInLock : createAndStart에서 컨테이너 잠금을 쥐고 하는 부분.
//
// 시작 결과가 정해질 때까지 잠금을 놓지 않는다. 생성과 시작 사이에 놓으면 다른 gocker가 먼저 시작할 수 있는데,
// 그것을 시작 실패로 보고 정리하면 남이 시작한 컨테이너를 지우게 된다. 다른 gocker의 start / stop / rm은 그동안 기다린다.
//
// waitShim이 nil이 아니면 시작하지 못한 컨테이너를 맡았던 shim이 남아 있다. shim이 끝나려면 이 잠금이 필요하므로,
// 여기서 기다리지 않고 잠금이 풀린 뒤에 호출자가 기다린다.
func (r *runcRuntime) createAndStartInLock(ctx context.Context, opts RunOptions, stdin *os.File, fg *foreground) (waitShim func(context.Context) error, err error) {
	id := opts.ID
	unlock, err := r.store.Lock(id)
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}
	defer unlock() // 패닉이 나도 풀린다

	if opts.Detach {
		_, err = r.createLocked(ctx, opts.CreateOptions, r.launchShim(ctx, id))
	} else {
		err = r.createForeground(ctx, opts, stdin, fg)
	}
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}
	if fg.proc.terminal != nil {
		feedTerminal(fg.proc.terminal, opts.Stdin, opts.TerminalSizes)
	}

	if err = r.startLocked(ctx, id); err == nil {
		return nil, nil
	}
	err = fmt.Errorf("start container: %w", err)

	// 호출자의 ctx가 취소되었어도 정리는 끝까지 한다. 포그라운드에서는 맡은 프로세스가 자기 자신이므로 기다리지 않는다.
	remove := func() error { return r.removeLocked(context.Background(), id, true) }
	var cErr error
	if opts.Detach {
		waitShim, cErr = r.endLocked(id, remove)
	} else {
		cErr = remove()
	}
	if cErr != nil {
		err = errors.Join(err, cleanupError(id, cErr))
	}
	return waitShim, err
}

// createForeground : shim 없이 gocker가 직접 `runc create`를 실행해 컨테이너의 부모가 되고, 맡은 컨테이너를 fg에 채운다.
// 호출 전에 reaper.Adopt가 불려 있어야 하고, 컨테이너 잠금을 쥐고 있어야 한다.
//
// shim처럼 컨테이너를 맡고 있다는 표시로 shim.lock을 쥔다. Run은 종료 코드를 기록하고 --rm이면 지운 다음 fg.release로 푼다.
func (r *runcRuntime) createForeground(ctx context.Context, opts RunOptions, stdin *os.File, fg *foreground) error {
	var err error
	fg.meta, err = r.createLocked(ctx, opts.CreateOptions, func() (err error) {
		if fg.release, err = shim.Hold(r.bundleMgr.Layout().ShimLockPath(opts.ID)); err != nil {
			return err
		}
		fg.proc, err = r.runcCreate(ctx, opts.ID, processIO{
			terminal: opts.Terminal,
			stdin:    stdin,
			stdout:   opts.Stdout,
			stderr:   opts.Stderr,
		})
		return err
	})
	return err
}

// containerExit 수거한 컨테이너 init 프로세스의 종료 상태
type containerExit struct {
	code int
	at   time.Time
	err  error // 종료 상태를 얻지 못한 이유. nil이 아니면 나머지는 의미가 없다.
}

// waitForExit : 입양한 컨테이너 init 프로세스(pid)가 끝날 때까지 기다려 종료 상태를 수거(reap)한다.
// 호출 전에 reaper.Adopt가 `runc create`보다 먼저 불려 있어야 한다. 레코드에 남기는 것은 호출자가 한다 (recordExit).
//
// 컨테이너가 이미 끝났어도 수거 전까지는 좀비로 남아 있으므로 종료 코드를 놓치지 않는다.
//
// ctx가 취소되면(이 프로세스가 SIGINT / SIGTERM을 받은 경우 등) 기다리기를 그만두는 대신 컨테이너를 끝낸다 (terminate).
// 컨테이너는 자신을 맡은 프로세스(포그라운드 run 또는 shim)와 수명을 같이한다: 그대로 반환하면 컨테이너가 돌볼 프로세스 없이
// 남고 종료 코드도 잃는다. 이 경우에도 반환값은 컨테이너의 실제 종료 코드이며, 취소 자체는 에러로 보고하지 않는다.
// grace는 취소되었을 때 종료 신호를 보내고 SIGKILL로 넘어가기 전까지 기다리는 시간이다.
func (r *runcRuntime) waitForExit(ctx context.Context, id string, pid int, grace time.Duration) containerExit {
	child, err := r.reaper.Child(pid) // 수거하기 전에 잡아 둔다. 그래야 수거한 뒤에 신호를 보내도 다른 프로세스에 가지 않는다
	if err != nil {
		return containerExit{err: fmt.Errorf("wait container process: %w", err)}
	}
	// wait는 ctx와 무관하게 끝까지 유지한다. 종료 상태는 한 번만 수거할 수 있으므로, 취소되었다고 wait를 버리면
	// 그 뒤에 컨테이너를 멈추더라도 종료 코드를 얻을 방법이 없다.
	exited := make(chan containerExit, 1)
	go func() {
		code, err := child.Wait(context.Background())
		exited <- containerExit{code, time.Now().UTC(), err}
	}()

	var exit containerExit
	select {
	case exit = <-exited:
	case <-ctx.Done():
		exit = r.terminate(id, child, exited, grace)
	}
	if exit.err != nil {
		exit.err = fmt.Errorf("wait container process: %w", exit.err)
	}
	return exit
}

// terminate : 취소된 실행의 컨테이너를 끝내고 wait 결과를 반환한다.
// stop과 같은 절차다: 종료 신호(기본 SIGTERM)를 보내 스스로 정리할 기회를 주고, grace 안에 끝나지 않으면 SIGKILL을 보낸다.
//
// stop과 달리 runc를 쓰지 않는다. 이 프로세스가 컨테이너의 부모이므로 exited(wait 결과)가 종료 순간을 정확히 알려주고, 신호도 직접
// 보낼 수 있다. 직접 보내는 것은 꼭 필요하다: systemd는 세션이나 시스템을 정리할 때 이 프로세스가 속한 cgroup 전체에 SIGTERM을
// 보내므로, 그때 새로 실행한 `runc kill`은 신호를 전하기 전에 죽을 수 있다. 그러면 컨테이너가 정리할 기회 없이 SIGKILL로 끝난다.
//
// 취소와 컨테이너의 종료가 겹칠 수 있다. 신호를 보내기 전마다 이미 끝났는지 확인하고, 확인한 직후에 끝나는 경우는 child가 막아 준다.
func (r *runcRuntime) terminate(id string, child reaper.Child, exited <-chan containerExit, grace time.Duration) containerExit {
	if exit, ok := exitWithin(exited, 0); ok {
		return exit
	}

	// 신호 전송이 실패해도 멈추지 않는다: 종료 신호를 못 보냈으면 바로 SIGKILL로 넘어가고,
	// 끝내 종료를 확인하지 못했을 때 그 원인으로 함께 보고한다.
	stopSignal := store.DefaultStopSignal
	if meta, err := r.store.Get(id); err == nil {
		stopSignal = meta.TerminationSignal()
	}
	termErr := signalChild(child, stopSignal)
	if termErr != nil {
		grace = 0
	}
	if exit, ok := exitWithin(exited, grace); ok {
		return exit
	}

	killErr := signalChild(child, "SIGKILL")
	if exit, ok := exitWithin(exited, r.killWaitTimeout); ok {
		return exit
	}
	return containerExit{err: errors.Join(
		fmt.Errorf("container %q is still running %s after SIGKILL", id, r.killWaitTimeout),
		termErr, killErr,
	)}
}

// exitWithin : timeout 안에 컨테이너가 끝나면 그 결과를 반환한다. 끝난 것과 시간이 다 된 것이 겹치면 끝난 것으로 본다.
func exitWithin(exited <-chan containerExit, timeout time.Duration) (exit containerExit, ok bool) {
	select {
	case exit = <-exited:
		return exit, true
	case <-time.After(timeout):
	}
	select {
	case exit = <-exited:
		return exit, true
	default:
		return containerExit{}, false
	}
}

// signalChild : 이 프로세스가 맡은 컨테이너의 init 프로세스에 직접 신호를 보낸다. name은 레코드의 stopSignal처럼 이름이나 번호다.
func signalChild(child reaper.Child, name string) error {
	sig, err := signal.ParseSignal(name)
	if err != nil {
		return fmt.Errorf("stop signal %q: %w", name, err)
	}
	return child.Signal(sig)
}

// withOwn : 이 프로세스가 맡은 컨테이너 own의 잠금을 잡고, 지금의 레코드를 do에 넘긴다.
//
// 기다리는 사이 다른 gocker 프로세스가 컨테이너를 삭제했다면 할 일이 없으므로 do를 부르지 않는다. 그 뒤에 같은 ID로 다른 컨테이너가
// 만들어졌을 때도 마찬가지다 (sameContainer). ID만 보면 남의 컨테이너를 고치거나 지우게 된다.
func (r *runcRuntime) withOwn(own *ContainerMetadata, do func(current *ContainerMetadata) error) error {
	unlock, err := r.store.Lock(own.ID)
	if err != nil {
		return err
	}
	defer unlock()

	current, err := r.store.Get(own.ID)
	if err == nil {
		err = sameContainer(own, current)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return do(current)
}

// recordExit : 이 프로세스가 맡은 컨테이너의 종료 코드와 종료 시각을 레코드에 남기고 STOPPED로 전환한다. 이미 지워졌으면 할 일이 없다.
func (r *runcRuntime) recordExit(own *ContainerMetadata, exit containerExit) error {
	err := r.withOwn(own, func(meta *ContainerMetadata) error {
		// RUNNING → STOPPED. 그 사이 stop이 먼저 STOPPED로 바꿨어도(같은 상태로의 전환) 종료 코드는 채운다.
		if err := meta.TransitionTo(StateStopped); err != nil {
			return err
		}
		// 시작하지 않은 컨테이너라면 끝난 것은 사용자의 명령이 아니라 시작을 기다리던 runc다. 그 종료 코드는 뜻이 없으므로 남기지 않는다.
		if !meta.StartedAt.IsZero() {
			meta.ExitCode = &exit.code
			meta.FinishedAt = exit.at
		}
		return r.store.Put(meta)
	})
	if err != nil {
		return fmt.Errorf("record exit code: %w", err)
	}
	return nil
}

// cleanup : 이 프로세스가 맡은 컨테이너를 강제로 지운다 (--rm). 이미 지워졌으면 할 일이 없다.
// remove를 쓰면 맡은 프로세스, 즉 자기 자신을 기다리게 되므로 지우는 부분만 실행한다.
// 호출자의 ctx가 취소된 뒤에도 정리는 끝까지 해야 하므로 별도의 컨텍스트를 쓴다.
func (r *runcRuntime) cleanup(own *ContainerMetadata) error {
	err := r.withOwn(own, func(*ContainerMetadata) error {
		return r.removeLocked(context.Background(), own.ID, true)
	})
	if err != nil {
		return cleanupError(own.ID, err)
	}
	return nil
}

func cleanupError(id string, err error) error {
	return fmt.Errorf("clean up container %s: %w", id, err)
}
