package shim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// watchInterval 잠금이 풀렸는지 확인하는 주기
const watchInterval = 10 * time.Millisecond

// shim이 살아 있는지는 PID가 아니라 파일 잠금(flock)으로 확인한다. PID는 재사용될 수 있지만, 잠금은 프로세스가 어떻게 끝나든
// 커널이 풀어 주므로 강제로 죽은 shim과 재부팅까지 정확히 구분된다.
//
// 포그라운드 run은 shim이 할 일을 직접 하므로 같은 잠금을 쥔다. 그래서 기다리는 쪽은 둘 중 누가 컨테이너를 맡았는지 구분하지 않는다.

// Hold : 컨테이너를 맡고 있다는 표시로 path의 잠금을 잡는다. 종료 코드 기록과 삭제(--rm)를 모두 마칠 때까지 쥐고 있어야 한다.
func Hold(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open shim lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another process is already in charge of this container: %w", err)
	}
	return func() { _ = f.Close() }, nil // 닫으면 잠금도 풀린다
}

// Watcher : 컨테이너를 맡은 프로세스(shim 또는 포그라운드 run)가 할 일을 마치기를 기다린다
type Watcher struct {
	lock *os.File // nil이면 기다릴 프로세스가 없다
}

// Watch : path의 잠금을 지켜보는 Watcher 생성. 기다리는 사이에 번들이 지워질 수 있으므로 파일을 미리 열어 둔다.
// 파일이 없으면(만들다 만 컨테이너, 이 잠금이 없던 버전으로 실행한 컨테이너) 기다릴 프로세스가 없는 것이고 에러가 아니다.
func Watch(path string) (*Watcher, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Watcher{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open shim lock: %w", err)
	}
	return &Watcher{lock: f}, nil
}

// Alive : 맡은 프로세스에 할 일이 남아 있는지 확인한다. 기다리지 않는다.
func (w *Watcher) Alive() (bool, error) {
	if w.lock == nil {
		return false, nil
	}
	fd := int(w.lock.Fd())
	for {
		// 공유 잠금으로 확인하므로 여러 명령이 동시에 확인해도 서로를 shim으로 착각하지 않는다
		err := syscall.Flock(fd, syscall.LOCK_SH|syscall.LOCK_NB)
		switch {
		case err == nil:
			return false, syscall.Flock(fd, syscall.LOCK_UN)
		case errors.Is(err, syscall.EWOULDBLOCK):
			return true, nil
		case !errors.Is(err, syscall.EINTR):
			return false, fmt.Errorf("check shim lock: %w", err)
		}
	}
}

// Wait : 맡은 프로세스가 할 일을 마칠 때까지 최대 timeout 동안 기다린다. 그런 프로세스가 없거나 이미 마쳤으면 바로 반환한다.
func (w *Watcher) Wait(ctx context.Context, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()

	for {
		if alive, err := w.Alive(); err != nil || !alive {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("still not done after %s", timeout)
		case <-ticker.C:
		}
	}
}

// Close : 지켜보던 파일을 닫는다
func (w *Watcher) Close() {
	if w.lock != nil {
		_ = w.lock.Close()
	}
}
