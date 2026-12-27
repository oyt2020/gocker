package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/oyt2020/gocker/pkg/attach"
	"github.com/oyt2020/gocker/pkg/logs"
	"github.com/oyt2020/gocker/pkg/shim"
	"github.com/oyt2020/gocker/pkg/store"
)

const (
	// defaultShimExitTimeout 컨테이너가 끝난 뒤 shim이 끝나기를 기다리는 기본 시간.
	// shim에 남은 일은 남은 출력을 옮기고 레코드를 한 번 쓰는 것뿐이므로 정상이라면 곧바로 끝난다.
	defaultShimExitTimeout = 5 * time.Second
	// defaultShimRemoveTimeout shim이 컨테이너를 지우는 일까지 맡았을 때 기다리는 기본 시간. 파일이 많은 이미지는 지우는 데 오래 걸린다.
	defaultShimRemoveTimeout = time.Minute
)

// Shim : 백그라운드 컨테이너 id를 맡는 shim 프로세스의 본체 (`gocker shim <id>`).
//
// 포그라운드 run이 gocker 안에서 하는 일을 별도 프로세스에서 한다: subreaper가 되어 `runc create`를 실행하고, 컨테이너의 부모로 남아
// 출력을 container.log에 기록한다. `gocker attach`로 붙은 사람들과 컨테이너 사이의 입출력도 중계한다.
// 컨테이너가 끝나면 종료 코드를 레코드에 남기고, --rm으로 만들었으면 컨테이너를 지운다.
// 컨테이너를 시작하고 중지하는 것은 여전히 각 gocker 명령이 한다.
//
// ready는 컨테이너를 만든 결과를 자신을 띄운 gocker에 알린다. 그때까지 그 gocker가 컨테이너 잠금을 쥐고 기다리므로,
// ready를 부르기 전에는 잠금을 잡지 않는다.
//
// ctx가 취소되면(shim이 SIGTERM을 받은 경우) 컨테이너를 stop과 같은 절차로 끝내고 종료 코드를 기록한 뒤 반환한다.
func (r *runcRuntime) Shim(ctx context.Context, id string, ready func(error) error) error {
	var meta *ContainerMetadata
	var proc containerProcess
	var users *attach.Server // 붙어 있는 사람들
	release, err := shim.Hold(r.bundleMgr.Layout().ShimLockPath(id))
	if err == nil {
		defer release()
		users, err = attach.Listen(r.bundleMgr.Layout().AttachSocketPath(id))
	}
	if err == nil {
		defer users.Close()
		meta, proc, err = r.shimCreate(ctx, id, users)
		defer func() { _ = proc.closeOutput() }() // 도중에 그만두는 경로를 위한 것이다. 보통은 아래에서 닫는다.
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
	err = proc.closeOutput()
	err = errors.Join(r.recordExit(id, exit), err)
	if meta.AutoRemove {
		err = errors.Join(err, r.autoRemove(id))
	}
	// 할 일을 모두 마친 뒤에 알린다. 그래서 attach가 끝났을 때는 종료 코드가 기록되어 있고, --rm이면 컨테이너가 지워져 있다.
	users.Finish(exit.code)
	return err
}

// shimCreate : 컨테이너의 부모가 되어 `runc create`를 실행하고, 출력을 container.log에 기록하면서 users의 접속을 받기 시작한다
func (r *runcRuntime) shimCreate(ctx context.Context, id string, users *attach.Server) (meta *ContainerMetadata, proc containerProcess, err error) {
	if meta, err = r.store.Get(id); err != nil {
		return nil, proc, fmt.Errorf("get metadata: %w", err)
	}
	if err := r.reaper.Adopt(); err != nil {
		return nil, proc, fmt.Errorf("become child subreaper: %w", err)
	}

	// 컨테이너에 파일을 직접 연결하지 않고 shim이 옮긴다. 그래야 줄마다 시각과 출처를 남길 수 있다. 파일은 shim이 끝날 때 함께 닫힌다.
	file, err := os.OpenFile(r.bundleMgr.Layout().LogFilePath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, proc, fmt.Errorf("open container log file: %w", err)
	}
	log := logs.NewWriter(file)
	proc, err = r.runcCreate(ctx, id, processIO{
		terminal: meta.Terminal,
		stdout:   users.Stdout(log.Stream(logs.Stdout)),
		stderr:   users.Stderr(log.Stream(logs.Stderr)),
	})
	if err == nil {
		users.Serve(proc.terminal)
	}
	return meta, proc, err
}

// autoRemove : 끝난 컨테이너를 shim이 직접 지운다 (--rm).
// remove를 쓰면 컨테이너를 맡은 shim, 즉 자기 자신이 끝나기를 기다리게 되므로 지우는 부분만 실행한다.
func (r *runcRuntime) autoRemove(id string) error {
	unlock, err := r.store.Lock(id)
	if err != nil {
		return err
	}
	defer unlock()

	// 그 사이에 사용자가 rm으로 먼저 지웠으면 할 일이 없다
	if err := r.removeLocked(context.Background(), id, true); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("remove finished container: %w", err)
	}
	return nil
}

// endContainer : 컨테이너를 끝내거나 지우는 action을 컨테이너 잠금 안에서 실행하고, 성공하면 shim이 끝날 때까지 기다린다.
// 반환한 뒤에는 종료 코드가 기록되어 있고(--rm으로 만들었으면 컨테이너가 지워져 있고), 컨테이너에 딸린 프로세스가 남아 있지 않다.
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

	timeout := r.shimExitTimeout
	if meta, err := r.store.Get(id); err == nil && meta.AutoRemove {
		timeout = r.shimRemoveTimeout
	}

	err = action()
	unlock() // 레코드가 지워졌으면 잠금 파일도 함께 정리된다
	if err != nil {
		return err
	}
	if err := watcher.Wait(ctx, timeout); err != nil {
		return fmt.Errorf("container %q has ended, but its shim has not: %w", id, err)
	}
	return nil
}
