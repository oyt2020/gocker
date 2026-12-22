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

// minIDPrefix 이미지 ID로 지정할 때 필요한 최소 글자 수
const minIDPrefix = 4

// Manager 이미지 관리 인터페이스 (CLI에 대한 API 경계)
type Manager interface {
	// Pull : 레지스트리에서 이미지를 받아 로컬 저장소에 넣는다. 이미 있는 레이어는 다시 받지 않는다.
	Pull(ctx context.Context, name string, opts PullOptions) (PullResult, error)
	// List : 저장된 이미지를 이름순으로 반환한다
	List() ([]Image, error)
	// Remove : 이름 또는 이미지 ID(앞부분)로 이미지를 지운다. 다른 이미지가 함께 쓰는 레이어는 남긴다.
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
	name, err := m.resolveLocal(target)
	if err != nil {
		return RemoveResult{}, err
	}
	if err := m.store.Untag(name); err != nil {
		return RemoveResult{}, err
	}
	freed, err := m.store.Prune()
	if err != nil {
		return RemoveResult{}, fmt.Errorf("image %s was removed, but its layers were not: %w", name, err)
	}
	return RemoveResult{Name: name, Freed: freed}, nil
}

// resolveLocal : 이름 또는 이미지 ID의 앞부분으로 저장된 이미지의 전체 이름을 찾는다. 이름을 먼저 본다.
func (m *manager) resolveLocal(target string) (string, error) {
	images, err := m.List()
	if err != nil {
		return "", err
	}
	ref, refErr := ParseReference(target)
	if refErr == nil {
		for _, img := range images {
			if img.Name == ref.String() {
				return img.Name, nil
			}
		}
	}

	prefix := strings.TrimPrefix(target, "sha256:")
	var names []string
	if len(prefix) >= minIDPrefix {
		for _, img := range images {
			if strings.HasPrefix(img.ID.Encoded(), prefix) {
				names = append(names, img.Name)
			}
		}
	}
	switch {
	case len(names) == 1:
		return names[0], nil
	case len(names) > 1:
		return "", fmt.Errorf("image ID %q matches several names, use one of them instead: %s", target, strings.Join(names, ", "))
	case refErr != nil:
		return "", refErr
	default:
		return "", fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
}
