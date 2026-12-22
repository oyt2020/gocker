package image

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/util"
)

// ArchiveRootFS 로컬 rootfs 아카이브 파일의 경로
type ArchiveRootFS string

// Unpack : 아카이브를 dir에 푼다
func (a ArchiveRootFS) Unpack(ctx context.Context, dir string) error {
	return util.ExtractArchive(ctx, string(a), dir)
}

// Unpack : 이미지의 레이어를 아래층부터 차례로 dir에 푼다.
// 푼 내용이 이미지 설정에 적힌 것과 다르면 실패한다. 받을 때 digest를 검증했으므로, 다르다면 그 뒤에 저장소가 손상된 것이다.
func (i Image) Unpack(ctx context.Context, dir string) error {
	diffIDs := i.Config.RootFS.DiffIDs
	if len(diffIDs) != len(i.Layers) {
		return fmt.Errorf("image %s lists %d layers, but has %d", i.Name, len(diffIDs), len(i.Layers))
	}

	// 푸는 동안 다른 gocker 프로세스의 rmi가 레이어를 지우지 못하게 한다
	release, err := i.store.Retain()
	if err != nil {
		return err
	}
	defer release()

	for n, layer := range i.Layers {
		if err := i.unpackLayer(ctx, layer, diffIDs[n], dir); err != nil {
			return fmt.Errorf("unpack layer %d/%d of %s: %w", n+1, len(i.Layers), i.Name, err)
		}
	}
	return nil
}

func (i Image) unpackLayer(ctx context.Context, layer ocispec.Descriptor, diffID digest.Digest, dir string) error {
	f, err := i.store.OpenBlob(layer)
	if errors.Is(err, os.ErrNotExist) {
		// 이미지를 찾은 뒤 Retain을 잡기 전에 다른 프로세스가 이미지를 지웠다
		return fmt.Errorf("%w: it was removed while the container was being created", ErrNotFound)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return util.ApplyLayer(ctx, f, dir, diffID)
}

// RunsOnHost : 이 호스트에서 실행할 수 있는 플랫폼의 이미지인지 확인한다
func (i Image) RunsOnHost() bool {
	return platforms.Default().Match(i.Platform())
}
