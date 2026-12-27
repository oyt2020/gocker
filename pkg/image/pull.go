package image

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

	"github.com/oyt2020/gocker/pkg/registry"
)

var (
	// ErrNoPlatform 이미지가 요청한 플랫폼을 지원하지 않는다
	ErrNoPlatform = errors.New("image is not available for the requested platform")
	// ErrUnsupported gocker가 다루지 못하는 형식이다 (오래된 매니페스트, 컨테이너 이미지가 아닌 것 등)
	ErrUnsupported = errors.New("unsupported image format")
)

// maxParallelDownloads 동시에 내려받을 레이어 수
const maxParallelDownloads = 3

// LayerStatus 레이어 하나의 진행 상태
type LayerStatus int

const (
	LayerExists      LayerStatus = iota // 이미 저장소에 있어 받지 않는다
	LayerDownloading                    // 받기 시작했다
	LayerDone                           // 받고 검증까지 끝났다
)

// PullOptions Pull 옵션
type PullOptions struct {
	Platform string // 예: linux/arm64. 비어 있으면 호스트의 플랫폼
	// OnLayer 레이어의 상태가 바뀔 때 호출된다. 한 번에 하나씩만 호출된다.
	OnLayer func(layer ocispec.Descriptor, status LayerStatus)
}

// PullResult Pull 결과
type PullResult struct {
	Image   Image
	Updated bool // 새로 받았거나 다른 내용으로 바뀌었으면 true, 이미 최신이면 false
}

func (m *manager) Pull(ctx context.Context, name string, opts PullOptions) (PullResult, error) {
	ref, err := ParseReference(name)
	if err != nil {
		return PullResult{}, err
	}
	matcher := platforms.Default()
	if opts.Platform != "" {
		p, err := platforms.Parse(opts.Platform)
		if err != nil {
			return PullResult{}, fmt.Errorf("invalid platform %q: %w", opts.Platform, err)
		}
		matcher = platforms.Only(p)
	}

	img, previous, err := m.download(ctx, ref, matcher, opts.OnLayer)
	if err != nil {
		return PullResult{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	result := PullResult{Image: img, Updated: previous != img.Manifest.Digest}

	// 같은 이름이 새 이미지로 바뀌었으면, 이전 이미지만 쓰던 레이어를 정리한다
	if previous != "" && result.Updated {
		if _, err := m.store.Prune(); err != nil {
			return result, fmt.Errorf("%s was pulled, but layers of the previous image were not removed: %w", ref, err)
		}
	}
	return result, nil
}

// download : 이미지를 이루는 blob을 모두 저장한 뒤 이름을 붙인다.
//
// 순서는 "설정과 레이어 → 매니페스트 → 이름"이다. 도중에 실패하거나 취소되면 이름이 붙지 않으므로 불완전한 이미지는
// 목록에 나타나지 않는다. 그때까지 받은 레이어는 남아서, 다시 받을 때 이어서 쓴다.
func (m *manager) download(ctx context.Context, ref Reference, matcher platforms.MatchComparer, onLayer func(ocispec.Descriptor, LayerStatus)) (Image, digest.Digest, error) {
	fail := func(err error) (Image, digest.Digest, error) { return Image{}, "", err }

	release, err := m.store.Retain()
	if err != nil {
		return fail(err)
	}
	defer release()

	desc, body, err := m.resolveManifest(ctx, ref, matcher)
	if err != nil {
		return fail(err)
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return fail(fmt.Errorf("unmarshal manifest: %w", err))
	}
	if err := checkManifest(manifest); err != nil {
		return fail(err)
	}

	repo := ref.repository()
	config, err := m.fetchConfig(ctx, repo, manifest)
	if err != nil {
		return fail(err)
	}
	if desc.Platform == nil {
		// 플랫폼별 목록(index)이 없는 이미지는 설정을 읽어야 플랫폼을 알 수 있다
		if !matcher.Match(config.Platform) {
			return fail(fmt.Errorf("%w (available: %s)", ErrNoPlatform, platforms.Format(config.Platform)))
		}
		desc.Platform = &ocispec.Platform{OS: config.OS, Architecture: config.Architecture, Variant: config.Variant}
	}

	if err := m.fetchLayers(ctx, repo, manifest.Layers, onLayer); err != nil {
		return fail(err)
	}
	if err := m.store.WriteBlob(desc, bytes.NewReader(body)); err != nil {
		return fail(err)
	}
	previous, err := m.store.Tag(ref.String(), desc)
	if err != nil {
		return fail(err)
	}
	desc.Annotations = map[string]string{ocispec.AnnotationRefName: ref.String()}
	img, err := m.load(desc)
	if err != nil {
		return fail(err)
	}
	return img, previous, nil
}

// resolveManifest : 이미지 이름을 플랫폼이 정해진 매니페스트 하나로 해석한다
func (m *manager) resolveManifest(ctx context.Context, ref Reference, matcher platforms.MatchComparer) (ocispec.Descriptor, []byte, error) {
	fail := func(err error) (ocispec.Descriptor, []byte, error) { return ocispec.Descriptor{}, nil, err }

	repo := ref.repository()
	desc, body, err := m.client.Manifest(ctx, repo, ref.identifier())
	if err != nil {
		return fail(err)
	}
	isIndex, err := inspectManifest(&desc, body)
	if err != nil {
		return fail(err)
	}
	if !isIndex {
		return desc, body, nil
	}

	var index ocispec.Index
	if err := json.Unmarshal(body, &index); err != nil {
		return fail(fmt.Errorf("unmarshal image index: %w", err))
	}
	child, err := selectPlatform(index.Manifests, matcher)
	if err != nil {
		return fail(err)
	}
	if err := child.Digest.Validate(); err != nil {
		return fail(fmt.Errorf("invalid manifest digest %q: %w", child.Digest, err))
	}

	// 이미 받은 매니페스트는 다시 요청하지 않는다 (레지스트리는 매니페스트 요청 횟수로 제한을 건다).
	// 저장된 것이 손상되었으면 읽기가 실패하므로 다시 받는다.
	desc = ocispec.Descriptor{MediaType: child.MediaType, Digest: child.Digest, Size: child.Size}
	if body, err = m.store.ReadBlob(desc); err != nil {
		if desc, body, err = m.client.Manifest(ctx, repo, child.Digest.String()); err != nil {
			return fail(err)
		}
	}

	if isIndex, err = inspectManifest(&desc, body); err != nil {
		return fail(err)
	} else if isIndex {
		return fail(fmt.Errorf("%w: nested image index", ErrUnsupported))
	}
	desc.Platform = child.Platform
	return desc, body, nil
}

// inspectManifest : 본문을 보고 플랫폼별 목록(index)인지 매니페스트인지 구분하고, 확정한 미디어 타입을 desc에 적는다.
// 본문에 적힌 미디어 타입을 HTTP 헤더보다 우선한다. 본문은 digest로 검증되지만 헤더는 그렇지 않기 때문이다.
func inspectManifest(desc *ocispec.Descriptor, body []byte) (isIndex bool, err error) {
	var probe struct {
		MediaType string            `json:"mediaType"`
		Manifests []json.RawMessage `json:"manifests"`
		Layers    []json.RawMessage `json:"layers"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return false, fmt.Errorf("unmarshal manifest: %w", err)
	}
	if probe.MediaType != "" {
		desc.MediaType = probe.MediaType
	}
	// 같은 문서가 index로도 매니페스트로도 읽히면 도구마다 다른 이미지로 해석할 수 있다
	if len(probe.Manifests) > 0 && len(probe.Layers) > 0 {
		return false, fmt.Errorf("%w: manifest has both layers and manifests", ErrUnsupported)
	}

	switch desc.MediaType {
	case ocispec.MediaTypeImageIndex, registry.MediaTypeDockerManifestList:
		return true, nil
	case ocispec.MediaTypeImageManifest, registry.MediaTypeDockerManifest:
		return false, nil
	default:
		return false, fmt.Errorf("%w: manifest type %q", ErrUnsupported, desc.MediaType)
	}
}

// selectPlatform : 목록에서 플랫폼에 가장 잘 맞는 매니페스트를 고른다
func selectPlatform(manifests []ocispec.Descriptor, matcher platforms.MatchComparer) (ocispec.Descriptor, error) {
	var candidates []ocispec.Descriptor
	var available []string
	for _, desc := range manifests {
		// 서명이나 빌드 기록처럼 이미지가 아닌 항목은 플랫폼이 없거나 unknown/unknown이다
		if desc.Platform == nil || desc.Platform.OS == "unknown" {
			continue
		}
		available = append(available, platforms.Format(*desc.Platform))
		if matcher.Match(*desc.Platform) {
			candidates = append(candidates, desc)
		}
	}
	if len(candidates) == 0 {
		return ocispec.Descriptor{}, fmt.Errorf("%w (available: %s)", ErrNoPlatform, strings.Join(available, ", "))
	}
	return slices.MinFunc(candidates, func(a, b ocispec.Descriptor) int {
		switch {
		case matcher.Less(*a.Platform, *b.Platform):
			return -1
		case matcher.Less(*b.Platform, *a.Platform):
			return 1
		default:
			return 0
		}
	}), nil
}

// checkManifest : 실행할 수 있는 컨테이너 이미지인지 확인한다. Helm 차트처럼 이미지가 아닌 것도 같은 형식으로 배포된다.
func checkManifest(manifest ocispec.Manifest) error {
	switch manifest.Config.MediaType {
	case ocispec.MediaTypeImageConfig, "application/vnd.docker.container.image.v1+json":
	default:
		return fmt.Errorf("%w: not a container image (config type %q)", ErrUnsupported, manifest.Config.MediaType)
	}
	if manifest.Config.Size > maxMetadataSize {
		return fmt.Errorf("%w: image config is too large (%d bytes)", ErrUnsupported, manifest.Config.Size)
	}
	for _, layer := range manifest.Layers {
		switch layer.MediaType {
		case ocispec.MediaTypeImageLayer, ocispec.MediaTypeImageLayerGzip, ocispec.MediaTypeImageLayerZstd,
			"application/vnd.docker.image.rootfs.diff.tar", "application/vnd.docker.image.rootfs.diff.tar.gzip",
			"application/vnd.docker.image.rootfs.diff.tar.zstd":
		default:
			return fmt.Errorf("%w: layer type %q", ErrUnsupported, layer.MediaType)
		}
	}
	return nil
}

// fetchConfig : 이미지 설정을 읽는다. 저장소에 없거나 손상되었으면 내려받는다.
func (m *manager) fetchConfig(ctx context.Context, repo registry.Repository, manifest ocispec.Manifest) (ocispec.Image, error) {
	var config ocispec.Image
	data, err := m.store.ReadBlob(manifest.Config)
	if err != nil {
		if err := m.downloadBlob(ctx, repo, manifest.Config); err != nil {
			return config, err
		}
		if data, err = m.store.ReadBlob(manifest.Config); err != nil {
			return config, err
		}
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return config, fmt.Errorf("unmarshal image config: %w", err)
	}
	if len(config.RootFS.DiffIDs) != len(manifest.Layers) {
		return config, fmt.Errorf("image config lists %d layers, but the manifest has %d", len(config.RootFS.DiffIDs), len(manifest.Layers))
	}
	return config, nil
}

// fetchLayers : 레이어를 병렬로 받는다. 하나라도 실패하면 나머지도 멈춘다.
func (m *manager) fetchLayers(ctx context.Context, repo registry.Repository, layers []ocispec.Descriptor, onLayer func(ocispec.Descriptor, LayerStatus)) error {
	var mu sync.Mutex
	report := func(layer ocispec.Descriptor, status LayerStatus) {
		if onLayer != nil {
			mu.Lock()
			defer mu.Unlock()
			onLayer(layer, status)
		}
	}

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(maxParallelDownloads)
	seen := make(map[digest.Digest]bool)
	for _, layer := range layers {
		if seen[layer.Digest] {
			continue // 내용이 같은 레이어(빈 레이어 등)가 한 이미지에 여러 번 나올 수 있다
		}
		seen[layer.Digest] = true
		g.Go(func() error {
			downloaded, err := m.fetchLayer(ctx, repo, layer, func() { report(layer, LayerDownloading) })
			if err != nil {
				return err
			}
			if downloaded {
				report(layer, LayerDone)
			} else {
				report(layer, LayerExists)
			}
			return nil
		})
	}
	return g.Wait()
}

// fetchLayer : 저장소에 없는 레이어만 내려받는다. onStart는 실제로 받기 시작할 때만 호출된다.
func (m *manager) fetchLayer(ctx context.Context, repo registry.Repository, layer ocispec.Descriptor, onStart func()) (downloaded bool, err error) {
	if has, err := m.store.HasBlob(layer); err != nil || has {
		return false, err
	}
	onStart()
	return true, m.downloadBlob(ctx, repo, layer)
}

func (m *manager) downloadBlob(ctx context.Context, repo registry.Repository, desc ocispec.Descriptor) error {
	rc, err := m.client.Blob(ctx, repo, desc)
	if err != nil {
		return err
	}
	defer rc.Close()
	return m.store.WriteBlob(desc, rc)
}
