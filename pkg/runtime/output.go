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
	// outputDrainTimeout 컨테이너가 끝난 뒤, 남은 출력이 더 나오기를 기다리는 최대 시간 (읽을 때마다 새로 센다)
	outputDrainTimeout = 500 * time.Millisecond
	// ptyReopenInterval 컨테이너가 자기 터미널을 모두 닫았을 때, 다시 열었는지 확인하는 주기
	ptyReopenInterval = 100 * time.Millisecond
)

// outputCopier : 컨테이너의 출력 하나를 끝까지 읽어 옮긴다. 출력은 가상 터미널(PTY)의 master 쪽이나 파이프의 읽는 쪽으로 나오고,
// 컨테이너를 맡은 프로세스(포그라운드 run 또는 shim)가 그것을 쥐고 있는다.
//
//   - 컨테이너가 끝날 때까지 닫지 않는다. PTY면 터미널이 끊기고(SIGHUP, 입출력 실패), 파이프면 컨테이너의 쓰기가 실패한다.
//   - 계속 읽는다. 커널은 조금만 쌓아 두므로(PTY 약 19KB, 파이프 64KB), 읽지 않으면 컨테이너가 출력하다가 멈춘다.
type outputCopier struct {
	src    *os.File
	ended  chan struct{} // 닫히면 컨테이너가 끝난 것이다
	copied chan error    // 출력을 모두 옮기면 그 결과가 들어온다

	closeOnce sync.Once
	err       error
}

// copyOutput : src로 나오는 출력을 dst로 옮기기 시작한다. dst가 nil이면 버린다. src는 close가 닫는다.
func copyOutput(src *os.File, dst io.Writer) *outputCopier {
	if dst == nil {
		dst = io.Discard
	}
	c := &outputCopier{src: src, ended: make(chan struct{}), copied: make(chan error, 1)}
	go func() { c.copied <- c.copyTo(dst) }()
	return c
}

// close : 컨테이너가 남긴 출력을 마저 옮기고 src를 닫는다. 컨테이너가 끝난 뒤에 부른다. 여러 번 불러도 된다.
// 반환한 뒤에는 dst에 더 쓰지 않는다. 옮기지 못한 출력이 있었으면 그 원인을 반환한다.
func (c *outputCopier) close() error {
	c.closeOnce.Do(func() {
		// 대기 중인 읽기를 깨워 끝난 것을 알린다. 깨울 수 없는 파일이면 영영 기다리게 되므로 결과를 받지 않는다.
		wakeErr := c.src.SetReadDeadline(time.Now())
		close(c.ended)
		if wakeErr == nil {
			c.err = <-c.copied
		}
		_ = c.src.Close()
	})
	return c.err
}

// copyTo : 컨테이너가 끝날 때까지 나오는 출력을 모두 dst에 옮긴다
func (c *outputCopier) copyTo(dst io.Writer) (writeErr error) {
	buf := make([]byte, 32*1024)
	for draining := false; ; {
		if draining {
			_ = c.src.SetReadDeadline(time.Now().Add(outputDrainTimeout))
		}
		n, err := c.src.Read(buf)
		if n > 0 {
			// 쓰지 못해도(디스크가 가득 참, 터미널 창이 닫힘) 계속 읽는다. 읽기를 멈추면 컨테이너까지 멈춘다.
			// 받는 쪽이 그만 받기로 한 것(EPIPE, 예: `| head`)은 잘못된 것이 아니므로 에러로 남기지 않는다.
			if _, err := dst.Write(buf[:n]); err != nil && writeErr == nil && !errors.Is(err, syscall.EPIPE) {
				writeErr = fmt.Errorf("container output was not fully written: %w", err)
			}
		}
		if err == nil {
			continue
		}

		// EIO는 PTY에서 컨테이너 쪽에 터미널을 연 프로세스가 없다는 뜻이다. 표준 입출력을 닫은 뒤에도 /dev/console로 다시 열 수 있으므로
		// 컨테이너가 끝나기 전에는 출력의 끝이 아니다. 시간 초과는 close가 깨운 것이다. 파이프의 끝(EOF)은 되돌릴 수 없으므로 바로 마친다.
		if draining || !errors.Is(err, syscall.EIO) && !errors.Is(err, os.ErrDeadlineExceeded) {
			return writeErr
		}
		select {
		case <-c.ended:
			draining = true
		case <-time.After(ptyReopenInterval):
		}
	}
}
