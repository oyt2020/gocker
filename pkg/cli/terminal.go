package cli

import (
	"io"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/oyt2020/gocker/pkg/runtime"
)

// 사용자의 터미널을 컨테이너의 가상 터미널에 연결할 때 필요한 것들. 포그라운드 run -t와 attach가 함께 쓴다.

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

const (
	// 분리 키: Ctrl+P와 Ctrl+Q를 차례로 누른다 (Docker와 같다)
	ctrlP = 0x10
	ctrlQ = 0x11

	// detachTimeout 분리 키보다 먼저 들어온 입력을 마저 보낼 시간. 컨테이너가 입력을 읽지 않으면 끝까지 보낼 수 없으므로 그 뒤에는 분리한다.
	detachTimeout = 500 * time.Millisecond
	// maxPendingInput 보내지 못하고 쌓아 둘 입력의 최대 크기 (바이트)
	maxPendingInput = 8 << 20
)

// detachReader : 키 입력을 그대로 넘기다가 분리 키를 만나면 detach를 부르고 입력을 끝낸다.
//
// 넘기는 쪽(Read)이 막혀 있어도 입력은 따로 계속 읽는다. 입력을 읽지 않는 컨테이너에 긴 글을 붙여넣으면 더 보낼 수 없게 되는데,
// 그 뒤에 누른 분리 키는 알아봐야 한다. raw 모드에서는 Ctrl+C로도 빠져나올 수 없기 때문이다.
type detachReader struct {
	input  io.Reader
	detach func()
	start  sync.Once

	mu       sync.Mutex
	changed  *sync.Cond // 아래 값이 바뀌었다
	pending  []byte     // 읽었지만 아직 넘기지 않은 입력
	ended    bool       // 더 들어올 입력이 없다
	detached bool       // 분리 키를 만나서 끝났다
}

func newDetachReader(input io.Reader, detach func()) *detachReader {
	r := &detachReader{input: input, detach: detach}
	r.changed = sync.NewCond(&r.mu)
	return r
}

// scan : 입력을 읽으면서 분리 키를 찾는다.
// Ctrl+P는 바로 넘기지 않고 다음 키를 본다. 분리하려는 것인지, 셸에서 이전 명령을 부르는 것인지 그때 알 수 있다.
func (r *detachReader) scan() {
	buf := make([]byte, 4096)
	for held, ended := false, false; !ended; {
		n, err := r.input.Read(buf)

		r.mu.Lock()
		for len(r.pending) > maxPendingInput {
			r.changed.Wait()
		}
		for _, key := range buf[:n] {
			if held && key == ctrlQ {
				r.detached = true
				break // 뒤의 입력은 버린다
			}
			if held {
				r.pending = append(r.pending, ctrlP)
			}
			if held = key == ctrlP; !held {
				r.pending = append(r.pending, key)
			}
		}
		if r.detached {
			time.AfterFunc(detachTimeout, r.detach)
		} else if err != nil && held { // 다음 키가 오지 않는다
			r.pending = append(r.pending, ctrlP)
		}
		ended = r.detached || err != nil
		r.ended = ended
		r.mu.Unlock()
		r.changed.Broadcast()
	}
}

func (r *detachReader) Read(p []byte) (int, error) {
	// 처음 넘길 때부터 읽는다. 컨테이너에 붙지 못하면 여기까지 오지 않으므로, 사용자가 미리 쳐 둔 다음 명령을 가로채지 않는다.
	r.start.Do(func() { go r.scan() })

	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.pending) == 0 && !r.ended {
		r.changed.Wait()
	}
	if len(r.pending) == 0 {
		if r.detached {
			r.detach() // 앞의 입력을 모두 넘겼으므로 더 기다릴 것이 없다
		}
		return 0, io.EOF
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	r.changed.Broadcast()
	return n, nil
}
