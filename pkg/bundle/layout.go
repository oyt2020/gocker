package bundle

import (
	"path/filepath"
)

const (
	// DefaultGockerRoot : 기본 gocker 저장소 경로
	DefaultGockerRoot = "/var/lib/gocker"

	// ContainersDirName : Bundle 디렉터리가 저장되는 디렉터리 이름
	ContainersDirName = "containers"

	// StateDirName : 컨테이너 메타데이터(레코드, 잠금 파일)가 저장되는 디렉터리 이름. 번들과 분리되어 store 패키지가 소유한다.
	StateDirName = "state"

	// ImagesDirName : 내려받은 이미지(OCI Image Layout)가 저장되는 디렉터리 이름. image 패키지가 소유한다.
	ImagesDirName = "images"

	// RootFSDirName : Bundle 디렉터리에 저장되는 RootFS 디렉터리 이름 (OCI Bundle 주요 폴더)
	RootFSDirName = "rootfs"

	// ConfigFileName : 컨테이너 설정 저장하는 파일 이름 (OCI Bundle 주요 파일)
	ConfigFileName = "config.json"

	// PidFileName : PID 저장 파일
	PidFileName = "container.pid"

	// LogFileName : 컨테이너 표준 출력/에러 로그 저장 파일
	LogFileName = "container.log"

	// RuncLogFileName : runc 런타임 자체 진단/에러 로그 저장 파일
	RuncLogFileName = "runc.log"

	// ShimLogFileName : shim 프로세스의 에러 로그 저장 파일 (문제가 없으면 비어 있다)
	ShimLogFileName = "shim.log"

	// ShimLockFileName : 컨테이너를 맡은 프로세스(shim 또는 포그라운드 run)가 할 일을 마칠 때까지 잡고 있는 잠금 파일 (shim 패키지 참고)
	ShimLockFileName = "shim.lock"

	// AttachSocketFileName : `gocker attach`가 접속하는 shim의 유닉스 소켓 (attach 패키지 참고)
	AttachSocketFileName = "attach.sock"
)

// Layout : 컨테이너 파일 및 디렉터리 경로 관리
type Layout struct {
	rootDir string
}

// NewLayout : 기본 디렉터리 경로 생성, 기본 값 (DefaultGockerRoot)
func NewLayout(rootDir string) *Layout {
	if rootDir == "" {
		rootDir = DefaultGockerRoot
	}
	return &Layout{rootDir: rootDir}
}

// ContainersDir : /var/lib/gocker/containers 반환
func (l *Layout) ContainersDir() string {
	return filepath.Join(l.rootDir, ContainersDirName)
}

// StateDir : /var/lib/gocker/state 반환 (메타데이터 저장소 루트)
func (l *Layout) StateDir() string {
	return filepath.Join(l.rootDir, StateDirName)
}

// ImagesDir : /var/lib/gocker/images 반환 (이미지 저장소 루트)
func (l *Layout) ImagesDir() string {
	return filepath.Join(l.rootDir, ImagesDirName)
}

// BundleDir : /var/lib/gocker/containers/<container-id> 반환
func (l *Layout) BundleDir(id string) string {
	return filepath.Join(l.ContainersDir(), id)
}

// RootFSDir : /var/lib/gocker/containers/<container-id>/rootfs 반환
func (l *Layout) RootFSDir(id string) string {
	return filepath.Join(l.BundleDir(id), RootFSDirName)
}

// ConfigPath : /var/lib/gocker/containers/<container-id>/config.json 반환
func (l *Layout) ConfigPath(id string) string {
	return filepath.Join(l.BundleDir(id), ConfigFileName)
}

// PidFilePath : /var/lib/gocker/containers/<container-id>/container.pid 반환
func (l *Layout) PidFilePath(id string) string {
	return filepath.Join(l.BundleDir(id), PidFileName)
}

// LogFilePath : /var/lib/gocker/containers/<container-id>/container.log 반환
func (l *Layout) LogFilePath(id string) string {
	return filepath.Join(l.BundleDir(id), LogFileName)
}

// RuncLogPath : /var/lib/gocker/containers/<container-id>/runc.log 반환
func (l *Layout) RuncLogPath(id string) string {
	return filepath.Join(l.BundleDir(id), RuncLogFileName)
}

// ShimLogPath : /var/lib/gocker/containers/<container-id>/shim.log 반환
func (l *Layout) ShimLogPath(id string) string {
	return filepath.Join(l.BundleDir(id), ShimLogFileName)
}

// ShimLockPath : /var/lib/gocker/containers/<container-id>/shim.lock 반환
func (l *Layout) ShimLockPath(id string) string {
	return filepath.Join(l.BundleDir(id), ShimLockFileName)
}

// AttachSocketPath : /var/lib/gocker/containers/<container-id>/attach.sock 반환
func (l *Layout) AttachSocketPath(id string) string {
	return filepath.Join(l.BundleDir(id), AttachSocketFileName)
}
