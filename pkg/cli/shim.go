package cli

import "github.com/oyt2020/gocker/pkg/shim"

// handleShim : 백그라운드 컨테이너를 맡을 프로세스로 실행된다. gocker가 자기 자신을 다시 실행할 때만 쓰는 명령이며,
// 사용자가 직접 실행하면 거부한다. 표준 출력과 표준 에러는 컨테이너 번들의 shim.log로 연결되어 있다.
// 신호를 다른 명령과 다르게 처리하므로 main의 ctx 대신 shim.Enter의 ctx를 쓴다.
func (d *Dispatcher) handleShim(args []string) error {
	if len(args) != 1 {
		return shim.ErrNotLaunched
	}
	ctx, ready, err := shim.Enter()
	if err != nil {
		return err
	}
	return d.rt.Shim(ctx, args[0], ready)
}
