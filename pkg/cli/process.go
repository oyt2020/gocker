package cli

import (
	"flag"
	"fmt"
	"os"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/image"
)

// processFlags create와 run이 함께 쓰는, 컨테이너 프로세스에 관한 플래그
type processFlags struct {
	env        envFlag
	workdir    string
	entrypoint *string // 지정하지 않은 것(nil)과 빈 문자열을 지정한 것은 뜻이 다르다 (image.Overrides)
}

func addProcessFlags(fs *flag.FlagSet) *processFlags {
	f := &processFlags{}
	fs.Var(&f.env, "e", "환경 변수 지정 `KEY=VALUE` (여러 번 사용 가능. KEY만 쓰면 현재 셸의 값을 전달)")
	fs.StringVar(&f.workdir, "w", "", "컨테이너 안의 작업 디렉터리 `경로` (절대 경로)")
	fs.Func("entrypoint", "이미지의 Entrypoint 대신 실행할 `명령` (빈 문자열이면 Entrypoint 없이 실행)", func(s string) error {
		f.entrypoint = &s
		return nil
	})
	return f
}

// resolve : 이미지 설정에 플래그와 명령어를 적용한다. 따르지 않는 이미지 설정이 있으면 표준 에러로 알린다.
func (f *processFlags) resolve(config ocispec.ImageConfig, command []string) (image.Process, error) {
	p, err := image.ResolveProcess(config, image.Overrides{
		Entrypoint: f.entrypoint,
		Command:    command,
		Env:        f.env,
		WorkingDir: f.workdir,
	})
	if err != nil {
		return image.Process{}, fmt.Errorf("실행할 프로세스 설정 실패: %w", err)
	}
	if p.IgnoredUser != "" {
		fmt.Fprintf(os.Stderr, "경고: 이 이미지는 사용자 %q로 실행하도록 지정되어 있지만, gocker는 root로 실행합니다\n", p.IgnoredUser)
	}
	if p.IgnoredStopSignal != "" {
		fmt.Fprintf(os.Stderr, "경고: 이미지가 지정한 종료 신호 %q를 알 수 없어 SIGTERM을 사용합니다\n", p.IgnoredStopSignal)
	}
	return p, nil
}

// envFlag 여러 번 쓸 수 있는 -e 플래그
type envFlag []string

func (e *envFlag) String() string { return strings.Join(*e, ",") }

// Set : "KEY"만 주면 gocker를 실행한 환경의 값을 쓴다. 그 환경에도 없으면 이름만 남겨, 이미지에 있던 변수를 없앤다.
func (e *envFlag) Set(s string) error {
	key, _, hasValue := strings.Cut(s, "=")
	if key == "" {
		return fmt.Errorf("환경 변수 이름이 비어 있습니다")
	}
	if !hasValue {
		if value, ok := os.LookupEnv(key); ok {
			s = key + "=" + value
		}
	}
	*e = append(*e, s)
	return nil
}
