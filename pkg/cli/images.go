package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
)

func (d *Dispatcher) handleImages(_ context.Context, args []string) error {
	imgCmd := flag.NewFlagSet("images", flag.ContinueOnError)

	imgName := imgCmd.String("name", "", "이미지 이름, 태그, 레지스트리 부분 일치 필터 (예: nginx, docker)")
	platform := imgCmd.String("platform", "", "이 플랫폼의 이미지만 출력 (예: linux/amd64, linux/arm64)")

	imgCmd.Usage = func() {
		fmt.Println("Usage: gocker images [OPTIONS]")
		fmt.Println("\n로컬에 있는 이미지 목록을 출력합니다.")
		fmt.Println("\nOptions:")
		imgCmd.PrintDefaults()

		fmt.Println("\nExamples:")
		fmt.Println("  # 로컬 이미지 전체 리스트")
		fmt.Println("  gocker images")

		fmt.Println("\n  # 특정 이름을 포함하는 이미지 리스트")
		fmt.Println("  gocker images --name=<포함할 이름>")

		fmt.Println("\n  # 특정 플랫폼 이미지 리스트")
		fmt.Println("  gocker images --platform=linux/amd64")
	}

	if err := imgCmd.Parse(args); err != nil {
		return err
	}

	remainArgs := imgCmd.Args()

	if len(remainArgs) != 0 {
		return fmt.Errorf("gocker images 명령은 추가 인자를 받지 않습니다. \n 도움말 'gocker images -h' 확인")
	}

	var filter platforms.Matcher
	if *platform != "" {
		p, err := platforms.Parse(*platform)
		if err != nil {
			return fmt.Errorf("잘못된 플랫폼 형식 %q: %w", *platform, err)
		}
		filter = platforms.OnlyStrict(p)
	}

	images, err := d.images.List()
	if err != nil {
		return fmt.Errorf("이미지 목록 조회 실패: %w", err)
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "REPOSITORY\tIMAGE ID\tSIZE\tPLATFORM STATUS"); err != nil {
		return err
	}

	host := platforms.Default()
	for _, img := range images {
		if !strings.Contains(strings.ToLower(img.Name), strings.ToLower(*imgName)) {
			continue
		}
		if filter != nil && !filter.Match(img.Platform()) {
			continue
		}
		status := "일치"
		if !host.Match(img.Platform()) {
			status = "불일치"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t[%s] %s (호스트 %s)\n",
			img.Name,
			shortDigest(img.ID),
			formatBytes(img.Size),
			status,
			platforms.Format(img.Platform()),
			platforms.DefaultString(),
		); err != nil {
			return err
		}
	}

	return tw.Flush()
}

// shortDigest : digest의 앞 12자리 (화면 출력용)
func shortDigest(d digest.Digest) string {
	return d.Encoded()[:12]
}

// formatBytes : 바이트 크기를 사람이 읽기 쉬운 단위로 변환
func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
