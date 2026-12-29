package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"

	"github.com/oyt2020/gocker/pkg/attach"
)

var (
	// ErrNotRunning 실행 중인 컨테이너에만 할 수 있는 일이다
	ErrNotRunning = errors.New("container is not running")
	// ErrNotAttachable 붙을 곳이 없다. 포그라운드 run의 입출력은 그것을 실행한 gocker가 쥐고 있고, shim이 죽었으면 쥐고 있는 프로세스가 없다.
	ErrNotAttachable = errors.New("container cannot be attached to")
	// ErrDisconnected 컨테이너가 끝나지 않았는데 연결이 끊겼다 (attach.ErrDisconnected 별칭)
	ErrDisconnected = attach.ErrDisconnected
)

// AttachOptions Attach 옵션
type AttachOptions struct {
	// Stdin / TerminalSizes 사용자의 키 입력과 터미널 크기. 가상 터미널이 없는 컨테이너는 입력을 받지 않으므로 쓰지 않는다.
	// 없으면 nil이다. TerminalSizes에는 지금 크기가 들어 있어야 하고, 바뀔 때마다 새 크기를 넣는다.
	Stdin         io.Reader
	TerminalSizes <-chan TerminalSize
	// Stdout / Stderr 컨테이너의 출력을 쓸 곳. 가상 터미널이 있는 컨테이너의 출력은 모두 Stdout으로 나온다.
	Stdout io.Writer
	Stderr io.Writer
}

// AttachResult Attach 결과
type AttachResult struct {
	Detached bool // 컨테이너가 끝나기 전에 빠져나왔다. 컨테이너는 계속 실행된다.
	ExitCode int  // Detached가 아니면 컨테이너의 종료 코드
}

// Attach : 실행 중인 백그라운드 컨테이너에 붙어, 컨테이너가 끝날 때까지 새로 나오는 출력을 보여 주고 입력을 전달한다.
//
// 이름이나 ID 접두어를 받지 않는다. 호출자는 먼저 Get으로 컨테이너를 찾아 가상 터미널이 있는지 확인하고
// 사용자의 터미널을 준비한다. 여기서 이름으로 다시 찾으면 그 사이에 같은 이름으로 만든 다른 컨테이너에 입력을 보낼 수 있다.
//
// ctx가 취소되면 컨테이너를 그대로 두고 빠져나온다. 포그라운드 run과 달리 컨테이너를 맡은 것은 shim이기 때문이다.
// 출력을 받던 쪽이 먼저 끝난 경우(`| head`)도 같다.
func (r *runcRuntime) Attach(ctx context.Context, id string, opts AttachOptions) (AttachResult, error) {
	meta, err := r.get(ctx, id)
	if err != nil {
		return AttachResult{}, err
	}
	if meta.State != StateRunning {
		return AttachResult{}, fmt.Errorf("container %q is %s: %w", id, meta.State, ErrNotRunning)
	}
	client, err := attach.Dial(r.bundleMgr.Layout().AttachSocketPath(id))
	if err != nil {
		return AttachResult{}, fmt.Errorf("container %q: %w: %w", id, ErrNotAttachable, err)
	}
	defer client.Close()

	if meta.Terminal {
		feedTerminal(client, opts.Stdin, opts.TerminalSizes)
	}

	var exitCode int
	ended := make(chan error, 1)
	go func() {
		var err error
		exitCode, err = client.CopyOutput(opts.Stdout, opts.Stderr)
		ended <- err
	}()
	select {
	case err = <-ended:
	case <-ctx.Done():
		_ = client.Close()
		<-ended // 반환한 뒤에는 출력을 쓰지 않는다
		return AttachResult{Detached: true}, nil
	}
	if errors.Is(err, syscall.EPIPE) {
		return AttachResult{Detached: true}, nil
	}
	return AttachResult{ExitCode: exitCode}, err
}
