package runtime

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// 파이프는 닫힌 뒤의 동작이 PTY와 다르므로(EIO 대신 EOF, 다시 열 수 없음) 터미널은 실제 PTY로 확인한다.

// openPTY : PTY를 하나 만들어 master와, 컨테이너가 열 slave의 경로를 반환한다 (실제로는 runc가 하는 일)
func openPTY(t *testing.T) (master *os.File, slavePath string) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pty: %v", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pty number: %v", err)
	}
	return master, fmt.Sprintf("/dev/pts/%d", n)
}

func openSlave(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty slave: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// writeSlave : 컨테이너처럼 터미널에 출력한다. 읽는 쪽이 없으면 커널 버퍼가 차서 멈추므로 시간을 제한한다.
func writeSlave(t *testing.T, slave *os.File, data string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := slave.WriteString(data)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write to pty: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the container is blocked on its output: nobody reads the pty")
	}
}

const (
	pending = 15_000  // 커널이 쌓아 두는 양(약 19KB) 안에 들어가는 출력
	large   = 200_000 // 계속 읽어 주지 않으면 다 쓸 수 없는 출력
)

// 컨테이너가 끝나기 직전에 쓴 출력까지 모두 옮긴다
func TestOutput_CopiesOutputLeftByContainer(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	slave := openSlave(t, path)
	var out bytes.Buffer
	copier := copyOutput(master, &out)

	want := strings.Repeat("x", large) + strings.Repeat("y", pending)
	writeSlave(t, slave, want)
	_ = slave.Close()

	begin := time.Now()
	if err := copier.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if out.String() != want {
		t.Fatalf("copied %d bytes, want %d", out.Len(), len(want))
	}
	// 터미널을 연 프로세스가 없으면 더 나올 출력도 없으므로 기다리지 않는다
	if elapsed := time.Since(begin); elapsed >= outputDrainTimeout {
		t.Fatalf("close took %s although nothing was left open", elapsed)
	}
}

// 표준 입출력을 모두 닫은 뒤 /dev/console을 다시 열어 출력하는 프로그램도 멈추지 않는다
func TestOutput_ContinuesAfterContainerReopensIt(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	var out bytes.Buffer
	copier := copyOutput(master, &out)

	slave := openSlave(t, path)
	writeSlave(t, slave, "before ")
	_ = slave.Close()
	time.Sleep(ptyReopenInterval / 2) // master의 읽기가 EIO로 실패하는 상태가 된다

	want := strings.Repeat("z", large)
	slave = openSlave(t, path)
	writeSlave(t, slave, want)
	_ = slave.Close()

	if err := copier.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if out.String() != "before "+want {
		t.Fatalf("copied %d bytes, want %d", out.Len(), len("before ")+len(want))
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// 출력을 저장하지 못해도(디스크가 가득 참, 터미널 창이 닫힘) 컨테이너를 멈추지 않는다. 이유는 close가 알려 준다.
func TestOutput_KeepsReadingWhenOutputFails(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	slave := openSlave(t, path)
	full := errors.New("no space left on device")
	copier := copyOutput(master, failingWriter{full})

	writeSlave(t, slave, strings.Repeat("x", large))
	_ = slave.Close()
	for range 2 { // 여러 번 닫아도 같은 결과를 돌려준다
		if err := copier.close(); !errors.Is(err, full) {
			t.Fatalf("close error = %v, want the reason the output was lost", err)
		}
	}
}

// slowWriter : 첫 번째 쓰기가 오래 걸리는 출력 대상
type slowWriter struct {
	bytes.Buffer
	delay time.Duration
	once  sync.Once
}

func (w *slowWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { time.Sleep(w.delay) })
	return w.Buffer.Write(p)
}

// 받는 쪽이 느려도 컨테이너가 남긴 출력을 버리지 않는다. 기다리는 시간은 "더 나오지 않는 시간"만 센다.
func TestOutput_SlowOutputLosesNothing(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	slave := openSlave(t, path)
	out := &slowWriter{delay: outputDrainTimeout + 100*time.Millisecond}
	copier := copyOutput(master, out)

	writeSlave(t, slave, strings.Repeat("x", pending))
	_ = slave.Close()
	if err := copier.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if out.Len() != pending {
		t.Fatalf("copied %d bytes, want %d", out.Len(), pending)
	}
}

// 컨테이너가 끝난 뒤에도 터미널을 연 프로세스가 남아 있으면, 나온 출력만 옮기고 포기한다
func TestOutput_CloseDoesNotWaitForStrayProcess(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	slave := openSlave(t, path) // 끝까지 닫지 않는다
	var out bytes.Buffer
	copier := copyOutput(master, &out)
	writeSlave(t, slave, "last words")

	closed := make(chan error, 1)
	go func() { closed <- copier.close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close is waiting for a process that never closes the terminal")
	}
	if out.String() != "last words" {
		t.Fatalf("output = %q, want what was written before the container ended", out.String())
	}
	if _, err := slave.WriteString("x"); err == nil {
		t.Fatal("the terminal must be closed")
	}
}

func TestOutput_CopiesInput(t *testing.T) {
	t.Parallel()
	master, path := openPTY(t)
	slave := openSlave(t, path)
	proc := containerProcess{terminal: master, outputs: []*outputCopier{copyOutput(master, nil)}}
	proc.copyInput(strings.NewReader("typed\n"))

	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 100)
		n, _ := slave.Read(buf)
		got <- string(buf[:n])
	}()
	select {
	case line := <-got:
		if line != "typed\n" {
			t.Fatalf("the container read %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the input did not reach the container")
	}
	_ = slave.Close()
	if err := proc.closeOutput(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// 옮길 출력도 터미널도 없으면(-t 없는 포그라운드 run) 할 일이 없다
func TestOutput_NothingToCopy(t *testing.T) {
	var proc containerProcess
	proc.copyInput(strings.NewReader("ignored"))
	if err := proc.closeOutput(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
