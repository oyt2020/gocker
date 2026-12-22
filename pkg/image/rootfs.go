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

// ErrLayerMissing 이미지의 레이어가 저장소에 없거나 손상되었다. 이미지를 다시 받으면 복구된다.
var ErrLayerMissing = errors.New("image layer is missing")

// ArchiveRootFS 로컬 rootfs 아카이브 파일의 경로
type ArchiveRootFS string

// Unpack : 아카이브를 dir에 푼다
func (a ArchiveRootFS) Unpack(ctx context.Context, dir string) error {
	return util.ExtractArchive(ctx, string(a), dir)
}

// Unpack : 이미지의 레이어를 아래층부터 차례로 dir에 푼다.
// 푼 내용이 이미지 설정에 적힌 것과 다르면 실패한다.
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
		err := i.unpackLayer(ctx, layer, diffIDs[n], dir)
		if errors.Is(err, ErrLayerMissing) {
			// 나머지 레이어도 손상되었는지 함께 확인해, 한 번만 다시 받으면 모두 복구되게 한다.
			// 여기서 실패해도 원래 에러를 알리는 것이 먼저이고, 남은 손상은 다음 실행에서 드러난다.
			for _, rest := range i.Layers[n+1:] {
				_, _ = i.store.DiscardDamaged(rest)
			}
		}
		if err != nil {
			return fmt.Errorf("unpack layer %d/%d of %s: %w", n+1, len(i.Layers), i.Name, err)
		}
	}
	return nil
}

func (i Image) unpackLayer(ctx context.Context, layer ocispec.Descriptor, diffID digest.Digest, dir string) error {
	f, err := i.store.OpenBlob(layer)
	if errors.Is(err, os.ErrNotExist) {
		// 손상되어 버려졌거나, 이미지를 찾은 뒤 Retain을 잡기 전에 다른 프로세스가 이미지를 지웠다
		return fmt.Errorf("%w: run 'gocker pull %s' to download it again", ErrLayerMissing, i.Name)
	}
	if err != nil {
		return err
	}
	defer f.Close()

	err = util.ApplyLayer(ctx, f, dir, diffID)
	if err == nil || ctx.Err() != nil {
		return err
	}
	// 받을 때 digest를 검증했으므로, 풀 수 없다면 그 뒤에 파일이 손상되었을 수 있다
	if discarded, dErr := i.store.DiscardDamaged(layer); dErr != nil {
		return errors.Join(err, dErr)
	} else if discarded {
		return fmt.Errorf("%w: the stored file was damaged and has been discarded (%w), run 'gocker pull %s' to download it again", ErrLayerMissing, err, i.Name)
	}
	return err
}

// RunsOnHost : 이 호스트에서 실행할 수 있는 플랫폼의 이미지인지 확인한다
func (i Image) RunsOnHost() bool {
	return platforms.Default().Match(i.Platform())
}
