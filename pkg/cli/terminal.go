package cli

import (
	"os"
	"os/signal"
	"slices"
	"syscall"

	"golang.org/x/term"

	"github.com/oyt2020/gocker/pkg/runtime"
)

// 사용자의 터미널을 컨테이너의 가상 터미널에 연결할 때 필요한 것들.

// makeRawTerminal : f가 터미널이면 raw 모드로 바꾸고, 되돌리는 함수를 반환한다. raw 모드에서는 Ctrl+C 같은 키도 처리하지 않고
// 그대로 컨테이너에 전달된다. f가 터미널이 아니거나 바꾸지 못하면 그대로 두고 진행한다.
func makeRawTerminal(f *os.File) (restore func()) {
	fd := int(f.Fd())
	if !term.IsTerminal(fd) {
		return func() {}
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return func() {}
	}
	return func() { _ = term.Restore(fd, oldState) }
}

// terminalSizes : 사용자 터미널의 크기를 알려 주는 채널. 지금 크기가 들어 있고, 창 크기가 바뀔 때마다 새 크기가 들어온다.
// files 가운데 첫 번째 터미널을 따른다. 터미널이 하나도 없으면(모두 파이프나 파일) nil을 반환한다.
func terminalSizes(files ...*os.File) <-chan runtime.TerminalSize {
	i := slices.IndexFunc(files, func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) })
	if i < 0 {
		return nil
	}
	fd := int(files[i].Fd())

	changed := make(chan os.Signal, 1)
	signal.Notify(changed, syscall.SIGWINCH) // 크기를 읽기 전에 등록해야 그 사이에 바뀐 것을 놓치지 않는다
	sizes := make(chan runtime.TerminalSize, 1)
	send := func() {
		// 크기가 정해지지 않은 터미널은 0으로 나온다
		if cols, rows, err := term.GetSize(fd); err == nil && cols > 0 && rows > 0 {
			sizes <- runtime.TerminalSize{Cols: uint16(cols), Rows: uint16(rows)}
		}
	}
	send()
	go func() {
		for range changed {
			send()
		}
	}()
	return sizes
}
