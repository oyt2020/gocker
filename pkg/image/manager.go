// Package image 레지스트리에서 받은 이미지를 저장하고, 이미지와 사용자 입력에서 컨테이너의 rootfs와 실행할 프로세스를 정한다.
package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/registry"
)

// ErrNotFound 로컬 저장소에 이미지가 없다
var ErrNotFound = errors.New("image not found")

// ErrChanged 지우려고 찾은 이미지가 그 사이에 다른 pull로 바뀌었다
var ErrChanged = errors.New("the image was updated in the meantime")

// minIDPrefix 이미지 ID로 지정할 때 필요한 최소 글자 수
const minIDPrefix = 4

// Manager 이미지 관리 인터페이스 (CLI에 대한 API 경계)
type Manager interface {
	// Pull : 레지스트리에서 이미지를 받아 로컬 저장소에 넣는다. 이미 있는 레이어는 다시 받지 않는다.
	Pull(ctx context.Context, name string, opts PullOptions) (PullResult, error)
	// Get : 이름 또는 이미지 ID(앞부분)로 저장된 이미지를 찾는다. 없으면 ErrNotFound.
	Get(target string) (Image, error)
	// List : 저장된 이미지를 이름순으로 반환한다
	List() ([]Image, error)
	// Remove : 이름 또는 이미지 ID(앞부분)로 이미지를 지운다. 다른 이미지가 함께 쓰는 레이어는 남긴다.
	// 찾은 뒤에 다른 pull이 그 이름을 새 이미지로 바꿨으면 아무것도 지우지 않고 ErrChanged를 반환한다.
	Remove(target string) (RemoveResult, error)
}

// Image 로컬 저장소에 있는 이미지
type Image struct {
	Name     string             // 전체 이름 (예: docker.io/library/nginx:latest)
	Manifest ocispec.Descriptor // 플랫폼이 정해진 매니페스트
	ID       digest.Digest      // 이미지 설정의 digest. 이름이 달라도 내용이 같으면 같다.
	Config   ocispec.Image
	Layers   []ocispec.Descriptor // 아래층부터
	Size     int64                // 내려받은(압축된) 크기

	store *Store // 레이어가 있는 저장소 (Unpack)
}

// Platform : 이미지의 플랫폼
func (i Image) Platform() ocispec.Platform { return i.Config.Platform }

// RemoveResult Remove 결과
type RemoveResult struct {
	Name  string
	Freed int64 // 확보한 바이트. 레이어를 다른 이미지가 쓰거나 저장소가 사용 중이면 0일 수 있다.
}

type manager struct {
	store  *Store
	client *registry.Client
}

// NewManager : Manager 생성
func NewManager(store *Store, client *registry.Client) Manager {
	return &manager{store: store, client: client}
}

func (m *manager) List() ([]Image, error) {
	entries, err := m.store.Entries()
	if err != nil {
		return nil, err
	}
	images := make([]Image, 0, len(entries))
	for _, entry := range entries {
		img, err := m.load(entry)
		if errors.Is(err, os.ErrNotExist) && !m.tagged(entryName(entry)) {
			continue // 목록을 읽는 사이 다른 프로세스가 지웠다
		}
		if err != nil {
			return nil, fmt.Errorf("read image %s: %w", entryName(entry), err)
		}
		images = append(images, img)
	}
	return images, nil
}

func (m *manager) tagged(name string) bool {
	entries, err := m.store.Entries()
	return err != nil || slices.ContainsFunc(entries, func(d ocispec.Descriptor) bool { return entryName(d) == name })
}

// load : index.json 항목에서 매니페스트와 이미지 설정을 읽어 Image를 만든다
func (m *manager) load(entry ocispec.Descriptor) (Image, error) {
	manifest, err := m.store.readManifest(entry)
	if err != nil {
		return Image{}, err
	}
	data, err := m.store.ReadBlob(manifest.Config)
	if err != nil {
		return Image{}, err
	}
	img := Image{
		Name:     entryName(entry),
		Manifest: entry,
		ID:       manifest.Config.Digest,
		Layers:   manifest.Layers,
		Size:     manifest.Config.Size,
		store:    m.store,
	}
	if err := json.Unmarshal(data, &img.Config); err != nil {
		return Image{}, fmt.Errorf("unmarshal image config: %w", err)
	}
	for _, l := range manifest.Layers {
		img.Size += l.Size
	}
	return img, nil
}

func (m *manager) Remove(target string) (RemoveResult, error) {
	img, err := m.Get(target)
	if err != nil {
		return RemoveResult{}, err
	}
	// 찾은 이미지일 때만 지운다. 그 사이에 다른 pull이 같은 이름을 새 이미지로 바꿨을 수 있다
	if err := m.store.Untag(img.Name, img.Manifest.Digest); err != nil {
		return RemoveResult{}, err
	}
	freed, err := m.store.Prune()
	if err != nil {
		return RemoveResult{}, fmt.Errorf("image %s was removed, but its layers were not: %w", img.Name, err)
	}
	return RemoveResult{Name: img.Name, Freed: freed}, nil
}

// Get : 이름을 먼저 보고, 없으면 이미지 ID로 찾는다
func (m *manager) Get(target string) (Image, error) {
	images, err := m.List()
	if err != nil {
		return Image{}, err
	}
	ref, refErr := ParseReference(target)
	if refErr == nil {
		for _, img := range images {
			if img.Name == ref.String() {
				return img, nil
			}
		}
	}

	prefix := strings.TrimPrefix(target, "sha256:")
	var matches []Image
	if len(prefix) >= minIDPrefix {
		for _, img := range images {
			if strings.HasPrefix(img.ID.Encoded(), prefix) {
				matches = append(matches, img)
			}
		}
	}
	switch {
	case len(matches) == 1:
		return matches[0], nil
	case len(matches) > 1:
		var names []string
		for _, img := range matches {
			names = append(names, img.Name)
		}
		return Image{}, fmt.Errorf("image ID %q matches several names, use one of them instead: %s", target, strings.Join(names, ", "))
	case refErr != nil:
		return Image{}, refErr
	default:
		return Image{}, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
}
