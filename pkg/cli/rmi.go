package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/oyt2020/gocker/pkg/image"
)

func (d *Dispatcher) handleRmi(_ context.Context, args []string) error {
	rmiCmd := flag.NewFlagSet("rmi", flag.ContinueOnError)

	rmiCmd.Usage = func() {
		fmt.Println("Usage: gocker rmi IMAGE [IMAGE...]")
		fmt.Println("\n하나 이상의 로컬 이미지를 삭제합니다. 다른 이미지가 함께 쓰는 레이어는 남습니다.")
		fmt.Println("이미지로 만든 컨테이너는 자기 rootfs를 따로 가지고 있어 영향을 받지 않습니다.")
		fmt.Println("\nExamples:")
		fmt.Println("  # 이름으로 삭제")
		fmt.Println("  gocker rmi nginx:latest")
		fmt.Println("\n  # 이미지 ID로 삭제 (gocker images의 IMAGE ID)")
		fmt.Println("  gocker rmi 55a13bb4bd5f")
	}

	if err := rmiCmd.Parse(args); err != nil {
		return err
	}

	targets := rmiCmd.Args()
	if len(targets) < 1 {
		return fmt.Errorf("삭제할 이미지를 지정해야 합니다. \n도움말 'gocker rmi -h' 확인")
	}

	for _, target := range targets {
		result, err := d.images.Remove(target)
		if errors.Is(err, image.ErrChanged) {
			return fmt.Errorf("이미지 %q을(를) 찾은 뒤에 다른 pull이 새 이미지로 바꿔서 삭제하지 않았습니다. 'gocker images'로 확인한 뒤 다시 시도하세요", target)
		}
		if err != nil {
			return fmt.Errorf("이미지 %q 삭제 실패: %w", target, err)
		}
		fmt.Printf("%s 삭제 (%s 확보)\n", result.Name, formatBytes(result.Freed))
	}

	return nil
}
