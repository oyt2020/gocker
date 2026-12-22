package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/oyt2020/gocker/pkg/bundle"
	"github.com/oyt2020/gocker/pkg/cli"
	ctd "github.com/oyt2020/gocker/pkg/containerd"
	"github.com/oyt2020/gocker/pkg/image"
	"github.com/oyt2020/gocker/pkg/registry"
	"github.com/oyt2020/gocker/pkg/runtime"
)

// containerd 기본 소켓 경로
const defaultContainerdSocket = "/run/containerd/containerd.sock"

func main() {
	ctx := signalContext()

	// 1. Phase 2 OCI / runc 기반 독립 런타임 초기화
	rt := runtime.NewContainerRuntime(nil, nil, nil, nil, nil, nil)

	// 2. 이미지 저장소와 레지스트리 클라이언트 (containerd를 쓰지 않는다)
	images := image.NewManager(image.NewStore(bundle.NewLayout("").ImagesDir()), registry.NewClient(nil))

	// 3. containerd 클라이언트 지연 생성 함수 (exec, version 호출 시에만 온디맨드 연결)
	ctdSupplier := func() (*ctd.Client, error) {
		return ctd.NewClient(defaultContainerdSocket)
	}

	dispatcher := cli.NewDispatcher(rt, images, ctdSupplier)

	if err := dispatcher.Execute(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "gocker: %v\n", err)
		os.Exit(1)
	}
}

// signalContext : 종료 신호를 받으면 취소되는 컨텍스트. 진행 중인 명령이 정리하고 반환할 기회를 준다.
//
//   - SIGINT(Ctrl+C), SIGTERM : 취소한 뒤 기본 동작으로 되돌린다. 한 번 더 받으면 gocker가 즉시 종료된다.
//   - SIGHUP(터미널 창이 닫힘) : 되돌리지 않고 계속 받는다. 창 하나를 닫아도 셸, sudo, 커널이 연달아 보내므로 되돌리면 정리하다가 죽는다.
//     nohup으로 실행해 이미 무시하고 있으면 그대로 둔다.
func signalContext() context.Context {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	if !signal.Ignored(syscall.SIGHUP) {
		ctx, _ = signal.NotifyContext(ctx, syscall.SIGHUP)
	}
	return ctx
}
