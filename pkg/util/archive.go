package util

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
)

// ExtractArchive : 로컬 rootfs 아카이브 파일을 destDir에 푼다.
// 압축 방식(무압축, gzip, zstd)은 확장자가 아니라 파일 내용으로 판별한다.
func ExtractArchive(ctx context.Context, archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	if err := ApplyLayer(ctx, f, destDir); err != nil {
		return fmt.Errorf("extract %s: %w", archivePath, err)
	}
	return nil
}

// ApplyLayer : 이미지 레이어(압축 여부와 무관한 tar 스트림) 하나를 destDir 위에 적용한다.
// 레이어가 여러 개면 아래층부터 순서대로 호출한다.
//
// 해제는 containerd의 archive 패키지에 맡긴다 (라이브러리만 사용하며 containerd 데몬은 필요 없다).
//   - 위층의 삭제 표시(.wh.*)를 만나면 아래층에서 풀어 둔 파일을 지운다.
//   - 하드링크, 특수 권한 비트(setuid, sticky 등), 소유자, 확장 속성을 보존한다.
//   - 모든 경로와 링크를 destDir 안에서만 해석하므로, 레이어가 destDir 밖의 파일을 건드릴 수 없다.
//
// 소유자를 바꾸려면 root 권한이 필요하다. root가 아니면 소유자는 적용하지 않는다 (root 없이 도는 단위 테스트용).
func ApplyLayer(ctx context.Context, layer io.Reader, destDir string) error {
	stream, err := compression.DecompressStream(layer)
	if err != nil {
		return fmt.Errorf("decompress layer: %w", err)
	}
	defer stream.Close()

	var opts []archive.ApplyOpt
	if os.Geteuid() != 0 {
		opts = append(opts, archive.WithNoSameOwner())
	}
	if _, err := archive.Apply(ctx, destDir, stream, opts...); err != nil {
		return fmt.Errorf("apply layer: %w", err)
	}

	// archive.Apply는 tar의 끝 표시까지만 읽는다. 압축 체크섬은 그 뒤에 있으므로 끝까지 읽어야 손상을 알 수 있다.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return fmt.Errorf("verify layer: %w", err)
	}
	return nil
}
