//go:build linux

package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/util"
)

const (
	// readyEnv 결과를 알릴 파이프의 fd 번호를 넘기는 환경 변수. gocker가 shim을 띄울 때만 설정하므로,
	// 사용자가 직접 실행한 경우를 구분하는 표시이기도 하다.
	readyEnv = "_GOCKER_SHIM_READY_FD"
	// readyFD os/exec의 ExtraFiles는 자식 프로세스에서 3번부터 번호가 매겨진다
	readyFD = 3
	// readyOK 컨테이너가 만들어졌다는 알림. 다른 내용이 오면 실패한 이유이고,
	// 아무 내용 없이 파이프가 닫히면 shim이 결과를 알리지 못하고 죽은 것이다.
	readyOK = "ok"

	// processName ps와 top에 보이는 이름 (커널의 제한은 15자)
	processName = "gocker-shim"
	// maxLogTail shim이 결과를 알리지 못하고 죽었을 때 에러에 붙이는 로그의 최대 길이
	maxLogTail = 1024
)

type processLauncher struct{}

// New : 실행 중인 gocker와 같은 실행 파일을 `gocker shim <id>`로 다시 실행하는 Launcher 생성
func New() Launcher {
	return processLauncher{}
}

func (processLauncher) Launch(ctx context.Context, id, logPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	logFile, err := util.OpenPrivateAppend(logPath)
	if err != nil {
		return fmt.Errorf("open shim log: %w", err)
	}
	defer logFile.Close()

	ready, notify, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create shim pipe: %w", err)
	}
	defer ready.Close()

	// gocker가 물려받은 fd(예: 셸 스크립트가 flock으로 잡고 있는 파일)가 shim에 넘어가면 컨테이너가 끝날 때까지 열려 있게 된다.
	// ExtraFiles로 지정한 것만 넘어가도록 나머지에 close-on-exec를 건다. 커널 5.11부터 되는 기능이라 실패는 무시한다.
	_ = unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_CLOEXEC)

	cmd := &exec.Cmd{
		Path: "/proc/self/exe", // 실행 중에 파일이 교체되어도 지금과 같은 코드가 뜬다
		Args: []string{"gocker", Command, id},
		Env:  append(os.Environ(), fmt.Sprintf("%s=%d", readyEnv, readyFD)),
		Dir:  "/", // 사용자의 현재 디렉터리를 붙잡고 있지 않는다
		// gocker의 stdout을 물려주면 `id=$(gocker run -d ...)`가 컨테이너가 끝날 때까지 멈춘다
		Stdout:     logFile,
		Stderr:     logFile,
		ExtraFiles: []*os.File{notify},
		// 새 세션에서 실행한다: 터미널이 닫히거나 사용자가 Ctrl+C를 눌러도 신호를 받지 않는다
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
	}
	err = cmd.Start()
	_ = notify.Close() // 쓰는 쪽이 shim에만 남아야, shim이 죽었을 때 읽기가 끝난다
	if err != nil {
		return fmt.Errorf("start shim: %w", err)
	}

	// 취소되면 shim에도 알려 runc create를 그만두게 한다. 그래도 결과를 끝까지 기다린다 (Launch의 설명 참고).
	unwatch := context.AfterFunc(ctx, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })
	msg, readErr := io.ReadAll(ready)
	if !unwatch() {
		return ctx.Err() // 컨테이너가 만들어졌더라도 shim은 이미 끝내는 중이다
	}

	switch {
	case readErr != nil:
		return fmt.Errorf("read shim result: %w", readErr)
	case string(msg) == readyOK:
		return cmd.Process.Release() // shim은 gocker보다 오래 산다. 기다리지 않는다.
	case len(msg) > 0:
		_ = cmd.Wait()
		return errors.New(string(msg))
	default:
		return fmt.Errorf("shim died before the container was created (%w): %s", waitError(cmd), logTail(logPath))
	}
}

// waitError : 결과를 알리지 못한 shim이 어떻게 끝났는지 에러로 돌려준다
func waitError(cmd *exec.Cmd) error {
	if err := cmd.Wait(); err != nil {
		return err
	}
	return errors.New("exit status 0")
}

// logTail : shim 로그의 끝부분 (읽을 수 없으면 빈 문자열)
func logTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > maxLogTail {
		data = data[len(data)-maxLogTail:]
	}
	return strings.TrimSpace(string(data))
}

// Enter : `gocker shim`으로 실행된 프로세스가 가장 먼저 부른다. 컨테이너가 끝날 때까지 남아 있도록 준비하고 둘을 반환한다.
//   - ctx    : 종료 요청(SIGINT / SIGTERM)을 받으면 취소된다
//   - notify : 자신을 띄운 gocker에 결과를 알린다. 한 번만 부를 수 있고, gocker가 이미 죽었으면 에러를 반환한다
func Enter() (ctx context.Context, notify func(result error) error, err error) {
	fd, err := strconv.Atoi(os.Getenv(readyEnv))
	if err != nil {
		return nil, nil, ErrNotLaunched
	}
	_ = os.Unsetenv(readyEnv)
	// 이 fd가 runc와 컨테이너로 넘어가면, shim이 닫아도 gocker는 컨테이너가 끝날 때까지 결과를 기다리게 된다
	syscall.CloseOnExec(fd)
	pipe := os.NewFile(uintptr(fd), "shim-ready")

	// shim이 컨테이너보다 먼저 죽으면 종료 코드를 잃으므로 다른 명령(main의 signalContext)과 다르게 처리한다. 첫 SIGINT / SIGTERM만
	// ctx 취소로 바꾸고, 그 뒤에 온 신호와 SIGHUP(systemd가 세션을 정리할 때 SIGTERM과 함께 보낸다)은 받아서 버린다.
	// 무시(SIG_IGN)로 두면 runc가 물려받으므로 채널로 받는다.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)
	ctx, _ = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	_ = os.WriteFile("/proc/self/comm", []byte(processName), 0) // 실패하면 이름이 "exe"로 보일 뿐이다

	return ctx, func(result error) error {
		msg := readyOK
		if result != nil {
			msg = result.Error()
		}
		_, err := pipe.WriteString(msg)
		if result == nil {
			protectFromOOM()
		}
		return errors.Join(err, pipe.Close())
	}, nil
}

// protectFromOOM : 메모리가 부족할 때 커널이 shim을 고르지 않게 한다. shim이 죽으면 컨테이너의 출력이 갈 곳을 잃고 종료 코드도 남지 않는데,
// 쓰는 메모리는 몇 MB뿐이라 죽여도 얻는 것이 없다. 이 값은 자식에게 이어지므로 컨테이너가 만들어진 뒤에 불러야 한다.
func protectFromOOM() {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("-999"), 0) // 실패하면 보호받지 못할 뿐이다 (root가 아닐 때 등)
}
