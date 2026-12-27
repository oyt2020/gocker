package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/image"
	"github.com/oyt2020/gocker/pkg/registry"
)

func (d *Dispatcher) handlePull(ctx context.Context, args []string) error {
	pullCmd := flag.NewFlagSet("pull", flag.ContinueOnError)

	platform := pullCmd.String("platform", "", "이미지를 다운로드할 대상 플랫폼 지정 (예: linux/amd64, linux/arm64)")

	pullCmd.Usage = func() {
		fmt.Println("Usage: gocker pull [OPTIONS] IMAGE")
		fmt.Println("\n공개 레지스트리에서 이미지를 다운로드합니다. (로그인이 필요한 비공개 이미지는 지원하지 않습니다)")
		fmt.Println("\nOptions:")
		pullCmd.PrintDefaults()

		fmt.Println("\nExamples:")
		fmt.Println("  # Docker Hub의 공식 이미지 다운로드 (docker.io/library/nginx:latest)")
		fmt.Println("  gocker pull nginx")

		fmt.Println("\n  # 다른 레지스트리의 이미지 다운로드")
		fmt.Println("  gocker pull quay.io/prometheus/prometheus:latest")

		fmt.Println("\n  # 특정 플랫폼의 이미지 다운로드")
		fmt.Println("  gocker pull --platform=linux/arm64 busybox")
	}

	if err := pullCmd.Parse(args); err != nil {
		return err
	}

	remainArgs := pullCmd.Args()

	if len(remainArgs) < 1 {
		return fmt.Errorf("다운로드할 이미지를 지정해야 합니다. \n도움말 'gocker pull -h' 확인")
	}
	if len(remainArgs) > 1 {
		return fmt.Errorf("이미지는 동시에 하나만 다운로드할 수 있습니다.\n도움말 'gocker pull -h' 확인")
	}

	_, err := d.pullImage(ctx, remainArgs[0], *platform, os.Stdout)
	return err
}

// pullImage : 이미지를 내려받으며 진행 상황과 결과를 w에 출력한다
func (d *Dispatcher) pullImage(ctx context.Context, name, platform string, w io.Writer) (image.Image, error) {
	result, err := d.images.Pull(ctx, name, image.PullOptions{
		Platform: platform,
		OnLayer: func(layer ocispec.Descriptor, status image.LayerStatus) {
			fmt.Fprintf(w, "%s: %s\n", shortDigest(layer.Digest), layerStatusText(layer, status))
		},
	})
	if err != nil {
		return image.Image{}, pullError(name, err)
	}

	summary := "다운로드 완료"
	if !result.Updated {
		summary = "이미 최신입니다"
	}
	fmt.Fprintf(w, "Digest: %s\n", result.Image.Manifest.Digest)
	fmt.Fprintf(w, "%s (%s) %s\n", result.Image.Name, platforms.Format(result.Image.Platform()), summary)
	return result.Image, nil
}

func layerStatusText(layer ocispec.Descriptor, status image.LayerStatus) string {
	switch status {
	case image.LayerExists:
		return "이미 있음"
	case image.LayerDownloading:
		return fmt.Sprintf("다운로드 중 (%s)", formatBytes(layer.Size))
	default:
		return "완료"
	}
}

// pullError : 사용자가 원인을 알기 어려운 실패에 설명을 덧붙인다
func pullError(name string, err error) error {
	hint := ""
	switch {
	case errors.Is(err, registry.ErrDenied):
		hint = "\n이미지 이름이 틀렸거나 비공개 이미지입니다. 로그인이 필요한 이미지는 지원하지 않습니다"
	case errors.Is(err, registry.ErrNotFound):
		hint = "\n이미지의 이름과 태그를 확인하세요"
	case errors.Is(err, registry.ErrRateLimited):
		hint = "\n레지스트리가 익명 다운로드 횟수를 제한하고 있습니다. 잠시 후 다시 시도하세요"
	case errors.Is(err, image.ErrNoPlatform):
		hint = "\n--platform으로 지원하는 플랫폼을 지정하세요"
	}
	return fmt.Errorf("이미지 %q 다운로드 실패: %w%s", name, err, hint)
}
