//go:build linux

package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestMain : Launch는 자기 실행 파일을 `<실행 파일> shim <id>`로 다시 실행한다. 테스트에서는 그것이 이 테스트 바이너리이므로,
// 그렇게 실행되었으면 테스트 대신 가짜 shim으로 동작한다. id로 어떤 shim을 흉내 낼지 고른다.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == Command {
		os.Exit(fakeShim(os.Args[2]))
	}
	os.Exit(m.Run())
}

func fakeShim(id string) int {
	// main은 첫 신호를 받은 뒤 기본 동작으로 되돌린다. 그래도 shim은 죽지 않아야 한다.
	mainCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(mainCtx, stop)

	ctx, ready, err := Enter()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	switch id {
	case "fails":
		_ = ready(errors.New("runc create: no such image"))
		return 1
	case "dies":
		fmt.Fprintln(os.Stderr, "panic: something broke")
		return 3
	case "slow": // 오래 걸리는 runc create. 취소되면 그만두고 결과를 알린다
		<-ctx.Done()
		fmt.Println("creation stopped")
		_ = ready(ctx.Err())
		return 1
	default: // 컨테이너를 만들고 남아 있는 shim. 종료 신호를 받으면 잠시 마무리한 뒤 끝난다
		describe()
		if err := ready(nil); err != nil {
			fmt.Println("ready:", err)
		}
		<-ctx.Done()
		fmt.Println("first signal")
		time.Sleep(300 * time.Millisecond) // 이 사이에 오는 신호에 죽으면 안 된다
		fmt.Println("clean exit")
		return 0
	}
}

// describe : shim이 어떤 환경에서 실행되고 있는지 로그에 남긴다
func describe() {
	sid, _ := unix.Getsid(0)
	cwd, _ := os.Getwd()
	stdin, _ := os.Readlink("/proc/self/fd/0")
	comm, _ := os.ReadFile("/proc/self/comm")
	fmt.Printf("pid=%d sid=%d cwd=%s stdin=%s comm=%s env=%q\n",
		os.Getpid(), sid, cwd, stdin, strings.TrimSpace(string(comm)), os.Getenv(readyEnv))
}

// launch : 남아 있는 shim을 띄우고 PID와 로그 경로를 반환한다. 테스트가 끝나면 정리한다.
func launch(t *testing.T) (pid int, logPath string) {
	t.Helper()
	logPath = filepath.Join(t.TempDir(), "shim.log")
	if err := New().Launch(context.Background(), "stays", logPath); err != nil {
		t.Fatalf("launch: %v", err)
	}
	pid = field(t, logPath, "pid")
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		_, _ = syscall.Wait4(pid, nil, 0, nil)
	})
	return pid, logPath
}

// shim.log에는 진단 정보가 남으므로 소유자만 읽을 수 있어야 한다
func TestShimLog_Private(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0))
	_, path := launch(t)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("shim.log mode=%#o, want 0600", mode)
	}
}

func field(t *testing.T, logPath, name string) int {
	t.Helper()
	for _, f := range strings.Fields(readLog(t, logPath)) {
		if v, ok := strings.CutPrefix(f, name+"="); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				t.Fatalf("field %s: %v", name, err)
			}
			return n
		}
	}
	t.Fatalf("no field %q in %q", name, readLog(t, logPath))
	return 0
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shim log: %v", err)
	}
	return string(data)
}

// 자신을 띄운 gocker와 끊어진 환경에서 실행되어야 한다: 새 세션, /dev/null 입력, 루트 디렉터리
func TestLaunch_DetachesFromGocker(t *testing.T) {
	pid, logPath := launch(t)

	if sid := field(t, logPath, "sid"); sid != pid {
		t.Errorf("shim must lead its own session: pid=%d sid=%d", pid, sid)
	}
	log := readLog(t, logPath)
	for _, want := range []string{"cwd=/ ", "stdin=/dev/null ", "comm=gocker-shim ", `env=""`} {
		if !strings.Contains(log, want) {
			t.Errorf("shim environment %q, want %q", log, want)
		}
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("shim must outlive Launch: %v", err)
	}
}

// SIGHUP은 버린다. 종료 신호를 받으면 ctx가 취소되고, 마무리하는 동안 신호를 더 받아도 죽지 않는다.
func TestLaunch_ShimSurvivesRepeatedSignals(t *testing.T) {
	pid, logPath := launch(t)
	send := func(sig syscall.Signal) {
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatalf("send %s: %v", sig, err)
		}
		time.Sleep(40 * time.Millisecond)
	}

	send(syscall.SIGHUP)
	if log := readLog(t, logPath); strings.Contains(log, "first signal") {
		t.Fatalf("SIGHUP must not stop the shim, log=%q", log)
	}
	send(syscall.SIGTERM)
	send(syscall.SIGHUP)
	send(syscall.SIGTERM)
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, 0, nil); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !ws.Exited() || ws.ExitStatus() != 0 || !strings.Contains(readLog(t, logPath), "clean exit") {
		t.Fatalf("shim must finish its work, status=%v log=%q", ws, readLog(t, logPath))
	}
}

// gocker가 물려받은 fd는 shim에 넘어가지 않는다. 넘어가면 `flock 9; gocker run -d ...` 같은 스크립트의 잠금이 컨테이너가 끝날 때까지 풀리지 않는다.
func TestLaunch_DoesNotLeakInheritedFiles(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], 0); err != nil { // close-on-exec가 없는, 셸에서 물려받은 것 같은 fd
		t.Fatalf("pipe: %v", err)
	}
	r := os.NewFile(uintptr(p[0]), "r")
	defer r.Close()

	launch(t)
	_ = unix.Close(p[1])

	eof := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 1))
		eof <- err
	}()
	select {
	case err := <-eof:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("read = %v, want EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the shim still holds a file inherited by gocker")
	}
}

func TestLaunch_FailureIsReported(t *testing.T) {
	err := New().Launch(context.Background(), "fails", filepath.Join(t.TempDir(), "shim.log"))
	if err == nil || err.Error() != "runc create: no such image" {
		t.Fatalf("launch error = %v, want the reason reported by the shim", err)
	}
}

// 결과를 알리지 못하고 죽으면 종료 상태와 로그로 원인을 보여 준다
func TestLaunch_DeathBeforeReadyIsReported(t *testing.T) {
	err := New().Launch(context.Background(), "dies", filepath.Join(t.TempDir(), "shim.log"))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "something broke") {
		t.Fatalf("launch error = %v, want the exit status and the shim log", err)
	}
}

// 취소되면 ctx 에러를 반환하되, shim이 하던 생성 작업이 끝난 다음에 반환한다 (그래야 호출자가 바로 치울 수 있다)
func TestLaunch_CancelWaitsForCreationToStop(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "shim.log")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	if err := New().Launch(ctx, "slow", logPath); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch error = %v, want context.DeadlineExceeded", err)
	}
	if log := readLog(t, logPath); !strings.Contains(log, "creation stopped") {
		t.Fatalf("Launch returned before the shim gave up, log=%q", log)
	}
}

func TestEnter_RejectsDirectRun(t *testing.T) {
	if _, _, err := Enter(); !errors.Is(err, ErrNotLaunched) {
		t.Fatalf("Enter error = %v, want ErrNotLaunched", err)
	}
}
