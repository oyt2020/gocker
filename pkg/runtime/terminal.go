package runtime

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/oyt2020/gocker/pkg/attach"
)

// TerminalSize 터미널의 크기 (글자 수. attach.Size 별칭)
type TerminalSize = attach.Size

// ptyMaster : 컨테이너의 가상 터미널(PTY)의 master 쪽. 여기에 쓴 것은 컨테이너에서 키 입력이 된다.
type ptyMaster struct{ *os.File }

// Resize : 터미널의 크기를 바꾼다. 달라졌으면 커널이 그 터미널에서 실행 중인 프로그램에 SIGWINCH로 알린다.
func (m ptyMaster) Resize(size TerminalSize) error {
	// 컨테이너가 끝나 터미널을 닫는 순간에 불릴 수 있다. Fd()로 얻은 번호는 그 사이 다른 파일의 것이 될 수 있지만, 이렇게 하면 다 쓸 때까지 닫히지 않는다.
	conn, err := m.SyscallConn()
	if err != nil {
		return err
	}
	ctlErr := conn.Control(func(fd uintptr) {
		err = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: size.Cols, Row: size.Rows})
	})
	return errors.Join(ctlErr, err)
}

// feedTerminal : 사용자의 키 입력과 터미널 크기를 컨테이너의 가상 터미널로 보내기 시작한다.
// terminal은 이 프로세스가 쥔 PTY이거나(포그라운드 run) shim에 붙은 연결이다(attach). input과 sizes는 없으면 nil이다.
//
// sizes에 이미 들어 있는 크기는 반환하기 전에 맞춘다. 그래서 컨테이너를 시작하기 전에 부르면 프로그램이 처음부터 맞는 크기를 본다.
func feedTerminal(terminal attach.Terminal, input io.Reader, sizes <-chan TerminalSize) {
	if sizes != nil {
		select {
		case size := <-sizes:
			_ = terminal.Resize(size)
		default:
		}
		go func() {
			for size := range sizes {
				_ = terminal.Resize(size)
			}
		}()
	}
	if input != nil {
		go func() { _, _ = io.Copy(terminal, input) }()
	}
}
