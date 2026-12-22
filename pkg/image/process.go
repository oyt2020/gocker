package image

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/sys/signal"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

// ErrNoCommand 이미지에도, 사용자 입력에도 실행할 명령이 없다
var ErrNoCommand = errors.New("no command specified")

// Overrides 사용자가 지정해 이미지 설정보다 우선하는 값
type Overrides struct {
	// Entrypoint nil이면 이미지의 Entrypoint를 쓴다. 빈 문자열이면 Entrypoint 없이 실행한다.
	// 어느 쪽이든 지정하면 이미지의 Cmd는 쓰지 않는다. Cmd는 원래 Entrypoint에 맞춰 쓴 인자이기 때문이다.
	Entrypoint *string
	Command    []string // 비어 있으면 이미지의 Cmd
	Env        []string // "KEY=VALUE"는 추가하거나 바꾸고, "KEY"는 이미지에 있던 변수를 없앤다
	WorkingDir string   // 비어 있으면 이미지의 WorkingDir. 절대 경로여야 한다.
}

// Process 이미지 설정과 사용자 입력을 합친, 컨테이너에서 실행할 프로세스의 설정
type Process struct {
	Args       []string
	Env        []string
	WorkingDir string // 이미지와 사용자 모두 지정하지 않았으면 빈 문자열
	StopSignal string // 컨테이너를 중지할 때 먼저 보낼 신호. 이미지가 지정하지 않았으면 빈 문자열

	// 이미지가 지정했지만 따르지 않는 값. 호출자가 사용자에게 알려야 한다. 없으면 빈 문자열이다.
	IgnoredUser       string // gocker는 컨테이너 프로세스를 root로만 실행한다
	IgnoredStopSignal string // 알 수 없는 신호 이름
}

// ArchiveConfig : 설정이 없는 로컬 rootfs 아카이브를 이미지처럼 다루기 위한 기본 설정
func ArchiveConfig() ocispec.ImageConfig {
	return ocispec.ImageConfig{Cmd: []string{"/bin/sh"}}
}

// ResolveProcess : 이미지 설정에 사용자 입력을 덮어써 실행할 프로세스를 정한다. 합치는 규칙은 Docker와 같다.
func ResolveProcess(config ocispec.ImageConfig, o Overrides) (Process, error) {
	entrypoint, cmd := config.Entrypoint, config.Cmd
	if o.Entrypoint != nil {
		entrypoint, cmd = nil, nil
		if *o.Entrypoint != "" {
			entrypoint = []string{*o.Entrypoint}
		}
	}
	if len(o.Command) > 0 {
		cmd = o.Command
	}
	p := Process{Args: slices.Concat(entrypoint, cmd)}
	if len(p.Args) == 0 {
		return Process{}, ErrNoCommand
	}

	var err error
	if p.Env, err = mergeEnv(config.Env, o.Env); err != nil {
		return Process{}, err
	}

	switch {
	case o.WorkingDir == "":
		if config.WorkingDir != "" {
			p.WorkingDir = path.Join("/", config.WorkingDir) // 이미지에 상대 경로가 적혀 있으면 / 를 기준으로 본다
		}
	case !path.IsAbs(o.WorkingDir):
		return Process{}, fmt.Errorf("working directory %q must be an absolute path", o.WorkingDir)
	default:
		p.WorkingDir = path.Clean(o.WorkingDir)
	}

	if config.StopSignal != "" {
		if p.StopSignal = normalizeSignal(config.StopSignal); p.StopSignal == "" {
			p.IgnoredStopSignal = config.StopSignal
		}
	}
	if !isRootUser(config.User) {
		p.IgnoredUser = config.User
	}
	return p, nil
}

// mergeEnv : base에 overrides를 순서대로 적용한다. 이미 있는 변수는 자리를 유지한 채 값만 바꾼다.
func mergeEnv(base, overrides []string) ([]string, error) {
	var env []string
	index := func(key string) int {
		return slices.IndexFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
	}
	set := func(key, kv string) {
		if i := index(key); i >= 0 {
			env[i] = kv
		} else {
			env = append(env, kv)
		}
	}

	for _, kv := range base {
		// 이름이 없거나 '='이 없는 항목은 환경 변수가 될 수 없다. runc가 거부하므로 버린다.
		if key, _, ok := strings.Cut(kv, "="); ok && key != "" {
			set(key, kv)
		}
	}
	for _, kv := range overrides {
		key, _, hasValue := strings.Cut(kv, "=")
		if key == "" {
			return nil, fmt.Errorf("invalid environment variable %q: name is empty", kv)
		}
		if hasValue {
			set(key, kv)
		} else if i := index(key); i >= 0 {
			env = slices.Delete(env, i, i+1)
		}
	}
	return env, nil
}

// normalizeSignal : 이미지에 적힌 신호("SIGQUIT", "quit", "3", "SIGRTMIN+3")를 runc가 이해하는 이름이나 번호로 바꾼다.
// 알 수 없는 신호면 빈 문자열을 반환한다.
func normalizeSignal(s string) string {
	sig, err := signal.ParseSignal(s)
	if err != nil {
		return ""
	}
	if name := unix.SignalName(sig); name != "" {
		return name
	}
	return strconv.Itoa(int(sig)) // 실시간 신호는 runc가 이름을 모르므로 번호로 전달한다
}

// isRootUser : 이미지의 User("", "0", "root", "0:0" 등)가 root를 뜻하는지 확인한다
func isRootUser(user string) bool {
	name, group, _ := strings.Cut(user, ":")
	isRoot := func(s string) bool { return s == "" || s == "0" || s == "root" }
	return isRoot(name) && isRoot(group)
}
