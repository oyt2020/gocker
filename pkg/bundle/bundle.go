package bundle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/oyt2020/gocker/pkg/util"
)

// OCI Bundle 파일 시스템 레이아웃
type Bundle struct {
	ID          string
	Path        string // 기본 Bundle 디렉터리 경로 (e.g. /var/lib/gocker/containers/<id>)
	RootFS      string // RootFS 경로 (e.g. /var/lib/gocker/containers/<id>/rootfs)
	ConfigPath  string // config.json 경로
	PidFilePath string // container.pid 경로
	LogPath     string // container.log 경로
	RuncLogPath string // runc.log 경로
}

// RootFSSource 컨테이너의 루트 파일 시스템을 만드는 방법 (로컬 아카이브, 이미지 등)
type RootFSSource interface {
	// Unpack : 빈 디렉터리 dir에 루트 파일 시스템을 푼다. 실패했을 때 dir을 치우는 것은 호출자의 책임이다.
	Unpack(ctx context.Context, dir string) error
}

// BundleManager : Bundle 디렉터리 관리 인터페이스
type BundleManager interface {
	Create(ctx context.Context, id string, rootfs RootFSSource) (*Bundle, error)
	Delete(id string) error
	Exists(id string) bool
	Get(id string) (*Bundle, error)
	List() ([]string, error)
	Layout() *Layout
}

type bundleManager struct {
	layout *Layout
}

// NewBundleManager : Layout 구조체를 이용해 BundleManager 생성 및 반환
func NewBundleManager(layout *Layout) BundleManager {
	if layout == nil {
		layout = NewLayout("")
	}
	return &bundleManager{layout: layout}
}

func (m *bundleManager) Layout() *Layout {
	return m.layout
}

func (m *bundleManager) bundleFor(id string) (*Bundle, error) {
	if err := util.ValidateID(id); err != nil {
		return nil, err
	}
	return &Bundle{
		ID:          id,
		Path:        m.layout.BundleDir(id),
		RootFS:      m.layout.RootFSDir(id),
		ConfigPath:  m.layout.ConfigPath(id),
		PidFilePath: m.layout.PidFilePath(id),
		LogPath:     m.layout.LogFilePath(id),
		RuncLogPath: m.layout.RuncLogPath(id),
	}, nil
}

// openContainersRoot : containers/를 연다. createIfMissing이면 없을 때 만들고, 소유자만 들어갈 수 있게 한다.
//
// rootfs의 파일은 컨테이너 안의 권한을 그대로 가진다. 이 폴더가 열려 있으면 호스트의 다른 사용자가 컨테이너의 파일과 로그를 읽고,
// 컨테이너가 만든 setuid 파일을 실행해 root 권한을 얻을 수 있다.
func (m *bundleManager) openContainersRoot(createIfMissing bool) (*os.Root, error) {
	cDir := m.layout.ContainersDir()
	if !createIfMissing {
		return os.OpenRoot(cDir)
	}

	if err := os.MkdirAll(filepath.Dir(cDir), 0755); err != nil { // state/, images/와 함께 쓰는 폴더
		return nil, fmt.Errorf("create containers dir: %w", err)
	}
	if err := os.Mkdir(cDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create containers dir: %w", err)
	}
	root, err := os.OpenRoot(cDir)
	if err != nil {
		return nil, err
	}
	if err := makePrivate(root); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("make %s private: %w", cDir, err)
	}
	return root, nil
}

// makePrivate : 이전 버전이 0755로 만든 폴더에서 다른 사용자의 권한을 없앤다. 다른 사용자가 소유한 폴더면 바꾸지 않고 거부한다.
func makePrivate(root *os.Root) error {
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	if err := util.CheckOwner(info); err != nil {
		return err
	}
	if info.Mode().Perm()&0077 == 0 {
		return nil
	}
	return root.Chmod(".", info.Mode().Perm()&^0077)
}

// Create : bundle 디렉터리를 만들고 RootFS를 푼다. 실패하거나 ctx가 취소되거나 패닉이 나면 만든 디렉터리를 지운다.
// rootfs가 nil이면 빈 rootfs 디렉터리만 만든다.
func (m *bundleManager) Create(ctx context.Context, id string, rootfs RootFSSource) (*Bundle, error) {
	b, err := m.bundleFor(id)
	if err != nil {
		return nil, err
	}

	if m.Exists(id) {
		return nil, fmt.Errorf("bundle for container %q already exists at %s", id, b.Path)
	}

	root, err := m.openContainersRoot(true)
	if err != nil {
		return nil, fmt.Errorf("open containers root: %w", err)
	}
	defer root.Close()

	if err := root.MkdirAll(filepath.Join(id, RootFSDirName), 0755); err != nil {
		return nil, fmt.Errorf("create bundle rootfs dir: %w", err)
	}

	unpacked := false
	defer func() {
		if !unpacked {
			_ = root.RemoveAll(id) // root 핸들을 통해 안전하게 롤백
		}
	}()
	if rootfs != nil {
		if err := rootfs.Unpack(ctx, b.RootFS); err != nil {
			return nil, fmt.Errorf("unpack rootfs: %w", err)
		}
	}
	unpacked = true
	return b, nil
}

// Delete : container ID로 Bundle 디렉터리 삭제
func (m *bundleManager) Delete(id string) error {
	if _, err := m.bundleFor(id); err != nil {
		return err
	}

	root, err := m.openContainersRoot(false)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open containers root: %w", err)
	}
	defer root.Close()

	if err := root.RemoveAll(id); err != nil {
		return fmt.Errorf("delete bundle %q: %w", id, err)
	}
	return nil
}

// Exists : container ID로 Bundle 디렉터리 존재하는 지 확인
func (m *bundleManager) Exists(id string) bool {
	if _, err := m.bundleFor(id); err != nil {
		return false
	}

	root, err := m.openContainersRoot(false)
	if err != nil {
		return false
	}
	defer root.Close()

	fi, err := root.Stat(id)
	return err == nil && fi.IsDir()
}

// Get : Exists로 Bundle 디렉터리 존재 확인 후 존재하면 Bundle 객체 반환
func (m *bundleManager) Get(id string) (*Bundle, error) {
	b, err := m.bundleFor(id)
	if err != nil {
		return nil, err
	}
	if !m.Exists(id) {
		return nil, fmt.Errorf("container %q not found", id)
	}
	return b, nil
}

// List : 모든 Bundle 디렉터리 ID 목록 반환
func (m *bundleManager) List() ([]string, error) {
	cDir := m.layout.ContainersDir()
	entries, err := os.ReadDir(cDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read containers directory: %w", err)
	}

	var ids []string
	for _, entry := range entries {
		if entry.IsDir() && util.IsValidID(entry.Name()) {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}
