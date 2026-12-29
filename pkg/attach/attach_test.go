package attach

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func listen(t *testing.T) (server *Server, path string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "attach") // 소켓의 경로는 107바이트까지라 테스트 이름이 들어가는 t.TempDir은 너무 길 수 있다
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path = filepath.Join(dir, "attach.sock")
	if server, err = Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	return server, path
}

func (s *Server) users() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// join : 붙어서 출력을 받을 준비가 될 때까지 기다린다
func join(t *testing.T, server *Server, path string) *Client {
	t.Helper()
	before := server.users()
	client, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	waitFor(t, "the server to accept", func() bool { return server.users() == before+1 })
	return client
}

type seen struct {
	stdout, stderr string
	exitCode       int
	err            error
}

// watch : 끝날 때까지 출력을 받는다
func watch(client *Client) <-chan seen {
	result := make(chan seen, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code, err := client.CopyOutput(&stdout, &stderr)
		result <- seen{stdout.String(), stderr.String(), code, err}
	}()
	return result
}

func write(t *testing.T, w io.Writer, text string) {
	t.Helper()
	if n, err := io.WriteString(w, text); n != len(text) || err != nil {
		t.Fatalf("write = %d, %v", n, err)
	}
}

// fakeTerminal : 받은 입력과 크기를 기록하는 가상 터미널
type fakeTerminal struct {
	stuck chan struct{} // nil이 아니면 닫힐 때까지 입력을 받지 않는다 (입력을 읽지 않는 컨테이너)

	mu    sync.Mutex
	input bytes.Buffer
	sizes []Size
	times []time.Time
}

func (f *fakeTerminal) Write(p []byte) (int, error) {
	if f.stuck != nil {
		<-f.stuck
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.input.Write(p)
}

func (f *fakeTerminal) Resize(size Size) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sizes = append(f.sizes, size)
	f.times = append(f.times, time.Now())
	return nil
}

func (f *fakeTerminal) typed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.input.String()
}

func (f *fakeTerminal) resized() []Size {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Size(nil), f.sizes...)
}

// 붙어 있는 모두가 같은 출력을 출처별로 받고, 컨테이너가 끝나면 종료 코드를 받는다. 로그에도 같은 출력이 남는다.
func TestAttach_EveryoneSeesOutputAndExitCode(t *testing.T) {
	server, path := listen(t)
	server.Serve(nil)
	var log bytes.Buffer
	stdout, stderr := server.Stdout(&log), server.Stderr(&log)

	write(t, stdout, "before anyone joined\n")
	first := watch(join(t, server, path))
	write(t, stdout, "one\n")
	second := watch(join(t, server, path))
	write(t, stderr, "two\n")
	server.Finish(137)

	if got := <-first; got != (seen{"one\n", "two\n", 137, nil}) {
		t.Errorf("first user got %+v", got)
	}
	if got := <-second; got != (seen{"", "two\n", 137, nil}) {
		t.Errorf("second user got %+v", got)
	}
	if log.String() != "before anyone joined\none\ntwo\n" {
		t.Errorf("log = %q", log.String())
	}
	if _, err := Dial(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dial after the container ended: %v", err)
	}
}

// Serve를 부르기 전(컨테이너를 만드는 중)에 온 접속도 놓치지 않는다
func TestAttach_WaitsForServe(t *testing.T) {
	server, path := listen(t)
	client, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server.Serve(nil)
	waitFor(t, "the early connection", func() bool { return server.users() == 1 })
	server.Finish(0)
	if got := <-watch(client); got.err != nil {
		t.Fatalf("got %+v", got)
	}
}

// 처음 붙으면 프로그램이 화면을 다시 그리도록 크기를 바꿨다가 되돌린다. 그 뒤에는 바뀐 크기만 전달한다.
func TestAttach_InputAndSize(t *testing.T) {
	server, path := listen(t)
	terminal := &fakeTerminal{}
	server.Serve(terminal)
	client := join(t, server, path)

	for _, size := range []Size{{80, 24}, {100, 30}} {
		if err := client.Resize(size); err != nil {
			t.Fatal(err)
		}
	}
	write(t, client, "ls\n")
	write(t, client, "\x03")
	waitFor(t, "the input", func() bool { return terminal.typed() == "ls\n\x03" })

	want := []Size{{80, 23}, {80, 24}, {100, 30}}
	if got := terminal.resized(); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("sizes = %v, want %v", got, want)
	}
	if gap := terminal.times[1].Sub(terminal.times[0]); gap < redrawDelay {
		t.Errorf("the size was restored after %s: programs do not notice such a short change", gap)
	}

	// 크기가 그대로인 새 사용자에게도 다시 그려 준다. 한 줄짜리 터미널에서도 0이 되지 않는다.
	if err := join(t, server, path).Resize(Size{80, 1}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second user", func() bool { return len(terminal.resized()) == 5 })
	if got := terminal.resized()[3:]; got[0] != (Size{80, 2}) || got[1] != (Size{80, 1}) {
		t.Fatalf("sizes for the second user = %v", got)
	}
}

// 가상 터미널이 없는 컨테이너에 보낸 입력은 버려지고, 출력은 그대로 받는다
func TestAttach_InputWithoutTerminalIsIgnored(t *testing.T) {
	server, path := listen(t)
	server.Serve(nil)
	client := join(t, server, path)
	write(t, client, "ignored")
	if err := client.Resize(Size{80, 24}); err != nil {
		t.Fatal(err)
	}
	result := watch(client)
	write(t, server.Stdout(io.Discard), "output")
	server.Finish(0)
	if got := <-result; got != (seen{"output", "", 0, nil}) {
		t.Fatalf("got %+v", got)
	}
}

// 출력을 받아 가지 않는 사람은 잠시 기다린 뒤 끊는다. 여럿이어도 컨테이너는 한 번만 기다리고, 다른 사람은 모두 받는다.
func TestAttach_StalledUsersAreDropped(t *testing.T) {
	server, path := listen(t)
	server.stall = 500 * time.Millisecond
	server.Serve(nil)
	var stalled []*Client
	for range 5 {
		stalled = append(stalled, join(t, server, path))
	}
	good := watch(join(t, server, path))

	chunk, stdout := strings.Repeat("x", 32*1024), server.Stdout(io.Discard)
	var waits []time.Duration // 출력이 막힌 시간들. 전체 시간은 느린 컴퓨터에서 얼마든지 길어질 수 있으므로 재지 않는다.
	for range 100 {
		begin := time.Now()
		write(t, stdout, chunk)
		if elapsed := time.Since(begin); elapsed >= server.stall {
			waits = append(waits, elapsed)
		}
	}
	if len(waits) != 1 || waits[0] > 3*server.stall { // 차례로 기다리면 5배가 된다
		t.Errorf("the container waited %v for stalled users, want %s once", waits, server.stall)
	}
	server.Finish(3)

	if got := <-good; len(got.stdout) != 100*len(chunk) || got.exitCode != 3 || got.err != nil {
		t.Errorf("a user who kept up got %d bytes, exit code %d, %v", len(got.stdout), got.exitCode, got.err)
	}
	for _, client := range stalled {
		got := <-watch(client)
		if !errors.Is(got.err, ErrDisconnected) || len(got.stdout) == 0 || len(got.stdout) >= 100*len(chunk) {
			t.Errorf("a stalled user got %d bytes, %v", len(got.stdout), got.err)
		}
	}
}

// 컨테이너가 끝나 소켓이 닫혀도, 그 전에 보낸 출력과 종료 코드는 받는다. 읽지 않은 입력이 남아 있어도 마찬가지다.
func TestAttach_OutputSurvivesClose(t *testing.T) {
	server, path := listen(t)
	terminal := &fakeTerminal{stuck: make(chan struct{})}
	defer close(terminal.stuck)
	server.Serve(terminal)
	client := join(t, server, path)
	for range 2 { // 첫 번째에서 막히므로 두 번째는 소켓에 남는다
		write(t, client, strings.Repeat("x", 50_000))
	}

	write(t, server.Stdout(io.Discard), "last words")
	server.Finish(5)
	if got := <-watch(client); got != (seen{"last words", "", 5, nil}) {
		t.Fatalf("got %+v", got)
	}
	// 읽지 않은 입력이 있는 채로 닫으면 커널이 이 에러를 남긴다. 이 상황을 제대로 만들었는지 확인한다.
	if _, err := client.conn.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("read after the exit code = %v, want ECONNRESET", err)
	}
}

// 떠난 사람은 목록에서 빠지고, 컨테이너의 출력에는 영향이 없다
func TestAttach_LeavingIsHarmless(t *testing.T) {
	server, path := listen(t)
	server.Serve(&fakeTerminal{})
	client := join(t, server, path)
	write(t, client, "typed just before leaving")
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to notice", func() bool { return server.users() == 0 })
	write(t, server.Stdout(io.Discard), "still running")
}

// 컨테이너가 끝났다는 알림 없이 연결이 끊기면(shim이 죽음) 종료 코드인 것처럼 보이지 않는다
func TestAttach_DisconnectedWithoutExitCode(t *testing.T) {
	server, path := listen(t)
	server.Serve(nil)
	client := join(t, server, path)
	server.Close()
	if got := <-watch(client); !errors.Is(got.err, ErrDisconnected) {
		t.Fatalf("got %+v", got)
	}
}

// 컨테이너가 끝나는 순간에 접수된 사람도 끊는다. 그대로 두면 오지 않을 종료 코드를 영영 기다린다.
func TestAttach_LateUserIsClosed(t *testing.T) {
	server, _ := listen(t)
	server.Finish(0)
	user, accepted := net.Pipe()
	defer user.Close()
	if server.add(accepted) {
		t.Fatal("a closed server must not take users")
	}
	_ = user.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := user.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read = %v, want EOF", err)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// 로그를 쓰지 못해도(디스크가 가득 참) 보고 있는 사람은 출력을 받는다. 결과는 로그의 것이다.
func TestAttach_LogFailureDoesNotHideOutput(t *testing.T) {
	server, path := listen(t)
	server.Serve(nil)
	result := watch(join(t, server, path))
	full := errors.New("no space left on device")
	if _, err := server.Stdout(failingWriter{full}).Write([]byte("hello")); !errors.Is(err, full) {
		t.Errorf("write error = %v, want the log's", err)
	}
	server.Finish(0)
	if got := <-result; got.stdout != "hello" || got.err != nil {
		t.Errorf("got %+v", got)
	}
}

// 소켓에 접속하면 컨테이너의 터미널에 입력할 수 있으므로, umask와 상관없이 만든 사용자만 쓸 수 있다
func TestListen_OnlyOwnerCanConnect(t *testing.T) {
	old := syscall.Umask(0)
	_, path := listen(t)
	syscall.Umask(old)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
}

// 모르는 종류의 메시지는 건너뛰고, 형식이 아닌 것은 거부한다
func TestMessageReader(t *testing.T) {
	stream := appendMessage(nil, kindStdout, []byte("hello"))
	stream = appendMessage(stream, kind('?'), nil)
	stream = append(stream, 'O', 0xff, 0xff, 0xff, 0xff)

	r := newMessageReader(bytes.NewReader(stream))
	if k, content, err := r.next(); k != kindStdout || string(content) != "hello" || err != nil {
		t.Fatalf("first message = %c %q %v", k, content, err)
	}
	if k, content, err := r.next(); k != kind('?') || len(content) != 0 || err != nil {
		t.Fatalf("second message = %c %q %v", k, content, err)
	}
	if _, _, err := r.next(); err == nil {
		t.Fatal("a message of 4GB must be rejected")
	}
}

// 닫으면 자기 소켓 파일만 지운다. 폴더가 지워지고 같은 경로에 다른 서버의 소켓이 생겼으면 그것은 그대로 둔다.
func TestClose_RemovesOnlyOwnSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "gk") // 소켓의 경로는 107바이트까지라 t.TempDir은 너무 길 수 있다
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bundle := filepath.Join(dir, "bundle")
	path := filepath.Join(bundle, "attach.sock")
	listen := func() *Server {
		t.Helper()
		if err := os.Mkdir(bundle, 0755); err != nil {
			t.Fatal(err)
		}
		server, err := Listen(path)
		if err != nil {
			t.Fatal(err)
		}
		return server
	}

	old := listen()
	if err := os.RemoveAll(bundle); err != nil {
		t.Fatal(err)
	}
	current := listen()
	old.Close()
	old.Close() // 여러 번 불러도 된다
	client, err := Dial(path)
	if err != nil {
		t.Fatalf("the new socket is gone: %v", err)
	}
	_ = client.Close()

	current.Close()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the server left its socket: %v", err)
	}
}
