package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/oyt2020/gocker/pkg/runtime"
)

func (d *Dispatcher) handleLogs(ctx context.Context, args []string) error {
	logsCmd := flag.NewFlagSet("logs", flag.ContinueOnError)

	follow := logsCmd.Bool("f", false, "컨테이너가 끝날 때까지 새 출력을 이어서 표시")
	logsCmd.BoolVar(follow, "follow", false, "-f와 같음")
	timestamps := logsCmd.Bool("t", false, "줄마다 앞에 시각(UTC)을 표시")
	logsCmd.BoolVar(timestamps, "timestamps", false, "-t와 같음")

	logsCmd.Usage = func() {
		fmt.Println("Usage: gocker logs [OPTIONS] CONTAINER")
		fmt.Println("\n백그라운드 컨테이너(run -d, create)가 남긴 출력을 표시합니다.")
		fmt.Println("\nOptions:")
		logsCmd.PrintDefaults()
		fmt.Println("\nExamples:")
		fmt.Println("  # 지금까지의 출력 확인")
		fmt.Println("  gocker logs web")
		fmt.Println("\n  # 시각과 함께, 새 출력을 계속 확인 (Ctrl+C로 중단)")
		fmt.Println("  gocker logs -f -t web")
	}

	if err := logsCmd.Parse(args); err != nil {
		return err
	}
	if logsCmd.NArg() != 1 {
		return fmt.Errorf("로그를 볼 컨테이너를 하나 지정해야 합니다. \n도움말 'gocker logs -h' 확인")
	}
	target := logsCmd.Arg(0)

	err := d.rt.Logs(ctx, target, runtime.LogOptions{
		Follow:     *follow,
		Timestamps: *timestamps,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	})
	if errors.Is(err, runtime.ErrNoLog) {
		return fmt.Errorf("컨테이너 %q의 로그가 없습니다 (포그라운드로 실행한 컨테이너의 출력은 저장하지 않습니다)", target)
	}
	if err != nil {
		return fmt.Errorf("컨테이너 %q 로그 조회 실패: %w", target, err)
	}
	return nil
}
