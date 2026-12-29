package attach

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	// stallTimeout 출력을 받아 가지 않는 사람을 기다려 주는 시간. 그동안은 컨테이너의 출력도 함께 멈춘다.
	// 짧으면 느린 네트워크로 붙은 사람이 쉽게 끊기고, 길면 멈춘 사람 하나가 서비스를 그만큼 세운다.
	// stop이 shim을 기다리는 시간(runtime의 defaultShimExitTimeout)보다는 짧아야 한다.
	stallTimeout = 3 * time.Second
	// redrawDelay 새로 붙은 사람에게 화면을 다시 그려 주려고 크기를 바꿨다가 되돌리기까지의 시간 (redraw 참고)
	redrawDelay = 50 * time.Millisecond
)

// Server : 컨테이너의 출력을 붙어 있는 모두에게 보내고, 그들의 입력을 컨테이너에 전달한다. shim이 하나씩 갖는다.
type Server struct {
	listener *net.UnixListener
	dir      *os.Root // 소켓 파일이 있는 폴더 (Close 참고)
	name     string   // 소켓 파일의 이름
	stall    time.Duration

	closeOnce sync.Once

	mu      sync.Mutex
	conns   map[net.Conn]struct{} // 붙어 있는 사람들
	closed  bool
	message []byte // 보낼 메시지를 만드는 버퍼
}

// Listen : path에 소켓을 만든다. 소켓을 만든 사용자(root)만 접속할 수 있다. Serve를 부르기 전에 온 접속은 그때까지 기다린다.
func Listen(path string) (*Server, error) {
	// 접속할 수 있는 사람은 컨테이너의 터미널에 입력할 수 있다. 소켓 파일이 생긴 뒤에 권한을 바꾸면 그 사이에 접속할 틈이 있으므로
	// 파일을 만들기(bind) 전에 소켓의 권한을 정한다. 리눅스는 그 권한으로 파일을 만든다.
	config := net.ListenConfig{Control: func(_, _ string, socket syscall.RawConn) error {
		var err error
		ctlErr := socket.Control(func(fd uintptr) { err = syscall.Fchmod(int(fd), 0600) })
		return errors.Join(ctlErr, err)
	}}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open attach socket dir: %w", err)
	}
	listener, err := config.Listen(context.Background(), "unix", path)
	if err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("listen on attach socket: %w", err)
	}
	s := &Server{
		listener: listener.(*net.UnixListener), dir: dir, name: filepath.Base(path),
		stall: stallTimeout, conns: make(map[net.Conn]struct{}),
	}
	s.listener.SetUnlinkOnClose(false) // 경로로 지우지 않고 Close가 직접 지운다
	return s, nil
}

// Serve : 접속을 받기 시작한다. terminal이 nil이면(가상 터미널이 없는 컨테이너) 받은 입력은 버린다.
func (s *Server) Serve(terminal Terminal) {
	go func() {
		for {
			conn, err := s.listener.Accept()
			if err != nil {
				return // Close가 닫았다
			}
			if s.add(conn) {
				go s.receive(conn, terminal)
			}
		}
	}()
}

func (s *Server) add(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) remove(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
	_ = conn.Close()
}

// receive : 한 사람이 보내는 입력을 떠날 때까지 컨테이너에 전달한다
func (s *Server) receive(conn net.Conn, terminal Terminal) {
	defer s.remove(conn)
	messages := newMessageReader(conn)
	for joined := false; ; {
		k, content, err := messages.next()
		if err != nil {
			return
		}
		switch {
		case terminal == nil:
		case k == kindInput:
			_, _ = terminal.Write(content) // 컨테이너가 끝났으면 실패한다. 곧 종료 코드를 알리고 끊는다.
		case k == kindSize && len(content) == 4:
			size := Size{Cols: binary.BigEndian.Uint16(content), Rows: binary.BigEndian.Uint16(content[2:])}
			if !joined {
				joined = true
				redraw(terminal, size)
			} else {
				_ = terminal.Resize(size)
			}
		}
	}
}

// redraw : 터미널을 size로 맞추면서, 실행 중인 프로그램이 화면을 다시 그리게 한다.
// 방금 붙은 사람은 지나간 출력을 보지 못하므로, 그러지 않으면 셸 프롬프트도 없는 빈 화면을 보게 된다.
//
// 프로그램은 크기가 바뀌었다는 신호(SIGWINCH)를 받으면 다시 그리는데, 커널은 크기가 그대로면 신호를 보내지 않는다.
// 그래서 한 줄 다르게 바꿨다가 되돌린다. 곧바로 되돌리면 bash나 python은 크기가 그대로라고 보고 그리지 않으므로 그 사이에 잠깐 기다린다.
func redraw(terminal Terminal, size Size) {
	other := size
	if other.Rows > 1 {
		other.Rows--
	} else {
		other.Rows++
	}
	_ = terminal.Resize(other)
	time.Sleep(redrawDelay)
	_ = terminal.Resize(size)
}

// Stdout / Stderr : 컨테이너의 출력을 log에 쓰고 붙어 있는 사람들에게도 보내는 Writer.
// 결과는 log에 쓴 결과다. 사람들에게 보내지 못한 것은 컨테이너의 문제가 아니므로 알리지 않는다.
func (s *Server) Stdout(log io.Writer) io.Writer { return tee{s, kindStdout, log} }
func (s *Server) Stderr(log io.Writer) io.Writer { return tee{s, kindStderr, log} }

type tee struct {
	server *Server
	kind   kind
	log    io.Writer
}

func (t tee) Write(p []byte) (int, error) {
	n, err := t.log.Write(p) // 로그가 먼저다. 받아 가지 않는 사람을 기다리느라 늦어지면 안 된다.
	t.server.send(t.kind, p)
	return n, err
}

// send : 붙어 있는 모두에게 메시지를 보낸다. 받아 가지 않는 사람은 stall만큼 기다린 뒤 끊는다.
//
// 바로 끊지 않는 이유는, 출력이 터미널이나 네트워크보다 빠른 것은 흔한 일이고 그때는 컨테이너가 늦추는 것이 자연스럽기 때문이다.
// 계속 기다리지 않는 이유는, 노트북을 덮고 간 사람 하나 때문에 컨테이너가 멈춰 있으면 안 되기 때문이다.
func (s *Server) send(k kind, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.conns) == 0 {
		return
	}
	s.message = appendMessage(s.message[:0], k, content)

	// 동시에 보낸다. 받아 가지 않는 사람이 여럿이어도 한 번만 기다린다.
	var sending sync.WaitGroup
	for conn := range s.conns {
		sending.Go(func() {
			_ = conn.SetWriteDeadline(time.Now().Add(s.stall))
			if _, err := conn.Write(s.message); err != nil {
				_ = conn.Close() // 목록에서는 receive가 뺀다
			}
		})
	}
	sending.Wait()
}

// Finish : 컨테이너가 끝났다고 알리고 모두 끊는다. 출력을 모두 보낸 뒤에 부른다.
func (s *Server) Finish(exitCode int) {
	s.send(kindExit, binary.BigEndian.AppendUint32(nil, uint32(exitCode)))
	s.Close()
}

// Close : 소켓을 지우고 모두 끊는다. 이미 보낸 것은 받는 쪽이 읽을 때까지 커널에 남아 있다. 여러 번 불러도 된다.
//
// 소켓 파일은 경로가 아니라 Listen이 열어 둔 폴더에서 지운다. 컨테이너가 이미 지워지고 같은 ID로 다른 컨테이너가 만들어졌으면
// 경로는 그 컨테이너의 소켓을 가리킨다. 폴더는 컨테이너마다 새로 만들므로, 열어 둔 폴더에는 자기 소켓만 있다.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		_ = s.dir.Remove(s.name) // 폴더와 함께 이미 지워졌으면 실패한다
		_ = s.dir.Close()
		_ = s.listener.Close()
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close()
	}
}
