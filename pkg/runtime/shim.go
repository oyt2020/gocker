package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/oyt2020/gocker/pkg/shim"
)

// defaultShimExitTimeout 컨테이너가 끝난 뒤 shim이 끝나기를 기다리는 기본 시간.
// shim에 남은 일은 레코드를 한 번 쓰는 것뿐이므로 정상이라면 곧바로 끝난다.
const defaultShimExitTimeout = 5 * time.Second

// Shim : 백그라운드 컨테이너 id를 맡는 shim 프로세스의 본체 (`gocker shim <id>`).
//
// 포그라운드 run이 gocker 안에서 하는 일을 별도 프로세스에서 한다: subreaper가 되어 `runc create`를 실행하고,
// 컨테이너의 부모로 남아 종료 코드를 레코드에 기록한다. 가상 터미널이 있으면 컨테이너가 끝날 때까지 쥐고 있으면서 출력을
// container.log로 옮긴다. 컨테이너를 시작하고 중지하는 것은 여전히 각 gocker 명령이 한다.
//
// ready는 컨테이너를 만든 결과를 자신을 띄운 gocker에 알린다. 그때까지 그 gocker가 컨테이너 잠금을 쥐고 기다리므로,
// ready를 부르기 전에는 잠금을 잡지 않는다.
//
// ctx가 취소되면(shim이 SIGTERM을 받은 경우) 컨테이너를 stop과 같은 절차로 끝내고 종료 코드를 기록한 뒤 반환한다.
func (r *runcRuntime) Shim(ctx context.Context, id string, ready func(error) error) error {
	var proc containerProcess
	release, err := shim.Hold(r.bundleMgr.Layout().ShimLockPath(id))
	if err == nil {
		defer release()
		proc, err = r.shimCreate(ctx, id)
		defer func() { _ = proc.terminal.close() }() // 도중에 그만두는 경로를 위한 것이다. 보통은 아래에서 닫는다.
	}
	if readyErr := ready(err); readyErr != nil && err == nil {
		// 결과를 받기 전에 gocker가 죽었다. 컨테이너 ID를 받은 사람이 없어 시작될 일도 없으므로 runc 컨테이너를 지운다.
		// 레코드와 번들은 "만들다 만 컨테이너"로 남아 rm으로 정리할 수 있다.
		err = errors.Join(fmt.Errorf("report to gocker: %w", readyErr), r.deleteRunc(context.Background(), id, true))
	}
	if err != nil {
		return err
	}

	exit := r.waitForExit(ctx, id, proc.pid, r.shimStopTimeout)
	if exit.err != nil {
		return exit.err
	}
	// 남은 출력을 먼저 옮긴다. 그래야 종료 코드가 보이는 순간에는 container.log도 완성되어 있다.
	outputErr := proc.terminal.close()
	return errors.Join(r.recordExit(id, exit), outputErr)
}

// shimCreate : 컨테이너의 부모가 되어 `runc create`를 실행한다
func (r *runcRuntime) shimCreate(ctx context.Context, id string) (proc containerProcess, err error) {
	meta, err := r.store.Get(id)
	if err != nil {
		return proc, fmt.Errorf("get metadata: %w", err)
	}
	if err := r.reaper.Adopt(); err != nil {
		return proc, fmt.Errorf("become child subreaper: %w", err)
	}

	pio := processIO{terminal: meta.Terminal}
	if meta.Terminal {
		// 가상 터미널의 출력은 컨테이너가 파일에 직접 쓸 수 없으므로 shim이 옮긴다. 파일은 shim이 끝날 때 함께 닫힌다.
		logFile, err := r.openLog(id)
		if err != nil {
			return proc, err
		}
		pio.stdout = logFile
	}
	return r.runcCreate(ctx, id, pio)
}

// endContainer : 컨테이너를 끝내거나 지우는 action을 컨테이너 잠금 안에서 실행하고, 성공하면 shim이 끝날 때까지 기다린다.
// 반환한 뒤에는 종료 코드가 기록되어 있고, 컨테이너에 딸린 프로세스가 남아 있지 않다.
//
// 컨테이너가 끝나면 shim도 컨테이너 잠금을 잡아 종료 코드를 기록한다. 그래서 반드시 잠금을 푼 뒤에 기다린다.
// shim의 잠금 파일은 번들과 함께 지워지므로 action을 실행하기 전에 열어 둔다.
func (r *runcRuntime) endContainer(ctx context.Context, id string, action func() error) error {
	unlock, err := r.store.Lock(id)
	if err != nil {
		return err
	}
	watcher, err := shim.Watch(r.bundleMgr.Layout().ShimLockPath(id))
	if err != nil {
		unlock()
		return err
	}
	defer watcher.Close()

	err = action()
	unlock() // 레코드가 지워졌으면 잠금 파일도 함께 정리된다
	if err != nil {
		return err
	}
	if err := watcher.Wait(ctx, r.shimExitTimeout); err != nil {
		return fmt.Errorf("container %q has ended, but its shim has not: %w", id, err)
	}
	return nil
}
