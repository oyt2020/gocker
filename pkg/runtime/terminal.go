package runtime

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
)

const (
	// ptyDrainTimeout 컨테이너가 끝난 뒤, 남은 PTY 출력이 더 나오기를 기다리는 최대 시간 (읽을 때마다 새로 센다)
	ptyDrainTimeout = 500 * time.Millisecond
	// ptyReopenInterval 컨테이너가 자기 터미널을 모두 닫았을 때, 다시 열었는지 확인하는 주기
	ptyReopenInterval = 100 * time.Millisecond
)

// terminal : 컨테이너에 할당한 가상 터미널(PTY)의 master 쪽. 컨테이너를 맡은 프로세스(포그라운드 run 또는 shim)가 쥐고 있는다.
//
//   - 컨테이너가 끝날 때까지 닫지 않는다. 닫으면 컨테이너의 터미널이 끊긴다: 프로세스가 SIGHUP을 받고 입출력이 실패한다.
//   - 출력을 계속 읽는다. 커널은 20KB쯤만 쌓아 두므로, 읽지 않으면 컨테이너가 출력하다가 멈춘다.
//
// 가상 터미널이 없는 컨테이너에서는 nil이고, 이때 메서드는 아무것도 하지 않는다.
type terminal struct {
	master *os.File
	ended  chan struct{} // 닫히면 컨테이너가 끝난 것이다
	copied chan error    // 출력을 모두 옮기면 그 결과가 들어온다

	closeOnce sync.Once
	outputErr error
}

// newTerminal : 컨테이너의 출력을 output으로 옮기기 시작한다. output이 nil이면 버린다. master는 terminal이 닫는다.
func newTerminal(master *os.File, output io.Writer) *terminal {
	if output == nil {
		output = io.Discard
	}
	t := &terminal{master: master, ended: make(chan struct{}), copied: make(chan error, 1)}
	go func() { t.copied <- t.copyOutput(output) }()
	return t
}

// copyInput : input에서 읽은 것을 컨테이너의 입력으로 넣기 시작한다. input이 nil이면 아무것도 하지 않는다.
func (t *terminal) copyInput(input io.Reader) {
	if t == nil || input == nil {
		return
	}
	go func() { _, _ = io.Copy(t.master, input) }()
}

// close : 컨테이너가 남긴 출력을 마저 옮기고 터미널을 닫는다. 컨테이너가 끝난 뒤에 부른다. 여러 번 불러도 된다.
// 반환한 뒤에는 output에 더 쓰지 않는다. 옮기지 못한 출력이 있었으면 그 원인을 반환한다.
func (t *terminal) close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		// 대기 중인 읽기를 깨워 끝난 것을 알린다. 깨울 수 없는 파일이면 영영 기다리게 되므로 결과를 받지 않는다.
		wakeErr := t.master.SetReadDeadline(time.Now())
		close(t.ended)
		if wakeErr == nil {
			t.outputErr = <-t.copied
		}
		_ = t.master.Close()
	})
	return t.outputErr
}

// copyOutput : 컨테이너가 끝날 때까지 나오는 출력을 모두 output에 옮긴다
func (t *terminal) copyOutput(output io.Writer) (writeErr error) {
	buf := make([]byte, 32*1024)
	for draining := false; ; {
		if draining {
			_ = t.master.SetReadDeadline(time.Now().Add(ptyDrainTimeout))
		}
		n, err := t.master.Read(buf)
		if n > 0 {
			// 쓰지 못해도(디스크가 가득 참, 터미널 창이 닫힘) 계속 읽는다. 읽기를 멈추면 컨테이너까지 멈춘다.
			if _, err := output.Write(buf[:n]); err != nil && writeErr == nil {
				writeErr = fmt.Errorf("container output was not fully written: %w", err)
			}
		}
		if err == nil {
			continue
		}

		// EIO는 컨테이너 쪽에 터미널을 연 프로세스가 없다는 뜻이다. 표준 입출력을 닫은 뒤에도 /dev/console로 다시 열 수 있으므로
		// 컨테이너가 끝나기 전에는 출력의 끝이 아니다. 시간 초과는 close가 깨운 것이다.
		if draining || !errors.Is(err, syscall.EIO) && !errors.Is(err, os.ErrDeadlineExceeded) {
			return writeErr
		}
		select {
		case <-t.ended:
			draining = true
		case <-time.After(ptyReopenInterval):
		}
	}
}
