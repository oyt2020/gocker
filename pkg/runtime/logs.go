package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/oyt2020/gocker/pkg/logs"
	"github.com/oyt2020/gocker/pkg/shim"
)

// ErrNoLog 컨테이너의 출력을 저장하지 않았다. 포그라운드 run의 출력은 사용자의 터미널로만 간다.
var ErrNoLog = errors.New("container has no log")

// logPollInterval 로그를 이어서 보여 주는 동안 새 출력이 있는지 확인하는 주기
const logPollInterval = 100 * time.Millisecond

// LogOptions Logs 옵션
type LogOptions struct {
	Follow     bool // 컨테이너가 끝날 때까지 새로 나오는 출력을 이어서 보여 준다
	Timestamps bool // 줄마다 앞에 시각(UTC)을 붙인다

	// 컨테이너의 표준 출력과 표준 에러를 쓸 곳. 가상 터미널이 있는 컨테이너의 출력은 모두 Stdout으로 나온다.
	Stdout io.Writer
	Stderr io.Writer
}

// logs : 컨테이너가 남긴 출력을 처음부터 보여 준다. 컨테이너가 끝났어도 삭제되기 전에는 볼 수 있다.
//
// Follow면 로그가 더 늘어날 수 없을 때까지, 즉 로그를 쓰는 shim이 끝날 때까지 이어서 보여 준다.
// 그만 보려고 ctx를 취소하는 것은 정상적인 사용이므로 에러가 아니다.
func (r *runcRuntime) logs(ctx context.Context, id string, opts LogOptions) error {
	file, err := os.Open(r.bundleMgr.Layout().LogFilePath(id))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("container %q: %w", id, ErrNoLog)
	}
	if err != nil {
		return fmt.Errorf("open container log: %w", err)
	}
	defer file.Close()

	watcher, err := shim.Watch(r.bundleMgr.Layout().ShimLockPath(id))
	if err != nil {
		return err
	}
	defer watcher.Close()

	reader := logs.NewReader(file)
	printer := logs.NewPrinter(opts.Stdout, opts.Stderr, opts.Timestamps)
	for {
		// 반드시 shim을 먼저 확인하고 읽는다. 읽은 다음에 확인하면, 그 사이에 마지막 출력을 쓰고 끝난 shim을 보고 멈추게 된다.
		writing, err := watcher.Alive()
		if err != nil {
			return err
		}
		if err := printLog(reader, printer, !writing); err != nil {
			return fmt.Errorf("print container log: %w", err)
		}
		if !writing || !opts.Follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(logPollInterval):
		}
	}
}

// printLog : 지금까지 쓰인 로그를 모두 출력한다. complete면 더 쓰일 일이 없으므로, 쓰다가 끊긴 마지막 줄까지 출력한다.
func printLog(reader *logs.Reader, printer *logs.Printer, complete bool) error {
	for {
		entry, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := printer.Print(entry); err != nil {
			return err
		}
	}
	if complete {
		if entry, ok := reader.Rest(); ok {
			if err := printer.Print(entry); err != nil {
				return err
			}
		}
	}
	return printer.Flush()
}
