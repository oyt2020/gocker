package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/oyt2020/gocker/pkg/runtime"
)

func (d *Dispatcher) handleAttach(ctx context.Context, args []string) error {
	attachCmd := flag.NewFlagSet("attach", flag.ContinueOnError)

	attachCmd.Usage = func() {
		fmt.Println("Usage: gocker attach CONTAINER")
		fmt.Println("\n실행 중인 백그라운드 컨테이너에 붙어 새로 나오는 출력을 표시합니다. 가상 터미널(-t)이 있으면 입력도 전달합니다.")
		fmt.Println("컨테이너가 끝나면 그 종료 코드로 끝납니다.")
		fmt.Println("\n컨테이너를 그대로 두고 빠져나오려면:")
		fmt.Println("  가상 터미널이 있는 컨테이너    Ctrl+P, Ctrl+Q를 차례로 누릅니다 (Ctrl+C는 컨테이너에 전달됩니다)")
		fmt.Println("  가상 터미널이 없는 컨테이너    Ctrl+C를 누릅니다")
		fmt.Println("\nExamples:")
		fmt.Println("  # 백그라운드에서 셸을 실행하고 붙기")
		fmt.Println("  gocker run -d -t --name box alpine sh")
		fmt.Println("  gocker attach box")
	}

	if err := attachCmd.Parse(args); err != nil {
		return err
	}
	if attachCmd.NArg() != 1 {
		return fmt.Errorf("붙을 컨테이너를 하나 지정해야 합니다. \n도움말 'gocker attach -h' 확인")
	}
	target := attachCmd.Arg(0)

	meta, err := d.rt.Get(ctx, target)
	if err != nil {
		return fmt.Errorf("컨테이너 %q 조회 실패: %w", target, err)
	}

	ctx, detach := context.WithCancel(ctx)
	defer detach()
	// 출력을 받던 쪽이 먼저 끝났을 때(`| head`) 바로 죽으면 터미널이 raw 모드로 남는다. 분리로 처리한다.
	ctx, _ = signal.NotifyContext(ctx, syscall.SIGPIPE)

	opts := runtime.AttachOptions{Stdout: os.Stdout, Stderr: os.Stderr}
	restore := func() {}
	if meta.Terminal {
		opts.Stdin = newDetachReader(os.Stdin, detach)
		opts.TerminalSizes = terminalSizes(os.Stdout, os.Stdin)
		restore = makeRawTerminal(os.Stdin)
	}
	// 이름이 아니라 위에서 찾은 컨테이너의 ID로 붙는다. 그 사이에 이름이 다른 컨테이너의 것이 되었을 수 있다
	result, err := d.rt.Attach(ctx, meta.ID, opts)
	restore()

	switch {
	case errors.Is(err, runtime.ErrNotRunning):
		return fmt.Errorf("컨테이너 %q이(가) 실행 중이 아닙니다. 상태는 'gocker ps -a', 지난 출력은 'gocker logs'로 확인하세요", target)
	case errors.Is(err, runtime.ErrNotAttachable):
		return fmt.Errorf("컨테이너 %q에 붙을 수 없습니다. 포그라운드로 실행했거나 컨테이너를 맡은 shim이 죽었습니다", target)
	case errors.Is(err, runtime.ErrDisconnected):
		return fmt.Errorf("컨테이너 %q와의 연결이 끊겼습니다. 출력을 오래 받지 않았거나 컨테이너를 맡은 shim이 죽었습니다. 놓친 출력은 'gocker logs'로 확인하세요", target)
	case err != nil:
		return fmt.Errorf("컨테이너 %q 연결 실패: %w", target, err)
	case result.Detached:
		_, _ = fmt.Fprintf(os.Stderr, "\n컨테이너 %q에서 빠져나왔습니다. 컨테이너는 계속 실행 중입니다.\n", target)
	case result.ExitCode != 0:
		os.Exit(result.ExitCode)
	}
	return nil
}
