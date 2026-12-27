package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/image"
	"github.com/oyt2020/gocker/pkg/runtime"
)

// containerSource create와 run이 컨테이너를 만드는 재료
type containerSource struct {
	name    string // 레코드에 남길 이미지 이름 (로컬 아카이브면 그 경로)
	rootfs  runtime.RootFSSource
	config  ocispec.ImageConfig
	command []string // 사용자가 준 명령어. 없으면 비어 있다.
}

// resolveSource : `[--rootfs ARCHIVE] | IMAGE [COMMAND] [ARG...]` 를 해석한다.
// 첫 인자는 항상 이미지다. --rootfs를 주면 이미지 대신 아카이브를 쓰므로 모든 인자가 명령어다.
func (d *Dispatcher) resolveSource(ctx context.Context, archive string, args []string) (containerSource, error) {
	if archive != "" {
		return containerSource{name: archive, rootfs: image.ArchiveRootFS(archive), config: image.ArchiveConfig(), command: args}, nil
	}
	if len(args) == 0 {
		return containerSource{}, fmt.Errorf("이미지를 지정해야 합니다 (로컬 아카이브는 --rootfs로 지정하세요)")
	}

	name := args[0]
	if looksLikeArchive(name) {
		return containerSource{}, fmt.Errorf("%q는 이미지 이름이 아닙니다. 로컬 아카이브는 '--rootfs %s'로 지정하세요", name, name)
	}
	img, err := d.findOrPull(ctx, name)
	if err != nil {
		return containerSource{}, err
	}
	if !img.RunsOnHost() {
		return containerSource{}, fmt.Errorf("%s는 %s용 이미지라 이 호스트(%s)에서 실행할 수 없습니다. 'gocker pull %s'로 다시 받으세요",
			img.Name, platforms.Format(img.Platform()), platforms.DefaultString(), name)
	}
	return containerSource{name: img.Name, rootfs: img, config: img.Config.Config, command: args[1:]}, nil
}

// findOrPull : 로컬에 있는 이미지를 찾고, 없으면 내려받는다.
// 진행 상황은 표준 에러로 출력한다. 표준 출력에는 컨테이너의 출력이나 컨테이너 ID만 나가야 스크립트에서 쓸 수 있다.
func (d *Dispatcher) findOrPull(ctx context.Context, name string) (image.Image, error) {
	img, err := d.images.Get(name)
	if errors.Is(err, image.ErrNotFound) {
		fmt.Fprintf(os.Stderr, "로컬에 %q 이미지가 없어 다운로드합니다\n", name)
		return d.pullImage(ctx, name, "", os.Stderr)
	}
	if err != nil {
		return image.Image{}, fmt.Errorf("이미지 %q 조회 실패: %w", name, err)
	}
	return img, nil
}

// looksLikeArchive : 이미지 이름이 아니라 파일을 가리키는 인자인지 확인한다
func looksLikeArchive(s string) bool {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return true
	}
	return slices.ContainsFunc([]string{".tar", ".tar.gz", ".tgz", ".tar.zst"}, func(ext string) bool { return strings.HasSuffix(s, ext) })
}
