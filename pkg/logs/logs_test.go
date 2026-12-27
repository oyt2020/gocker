package logs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

// newWriter : 부를 때마다 1초씩 흐르는 시계를 쓰는 Writer
func newWriter(file io.Writer) *Writer {
	w := NewWriter(file)
	now := time.Date(2026, 12, 22, 9, 15, 30, 120_000_000, time.UTC)
	w.now = func() time.Time {
		defer func() { now = now.Add(time.Second) }()
		return now
	}
	return w
}

func write(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if n, err := io.WriteString(w, s); err != nil || n != len(s) {
		t.Fatalf("write %q = %d, %v", s, n, err)
	}
}

// show : 로그를 처음부터 끝까지 출력한 결과
func show(t *testing.T, log string, timestamps bool) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	r, p := NewReader(strings.NewReader(log)), NewPrinter(&out, &errOut, timestamps)
	for {
		e, err := r.Next()
		if err != nil {
			break
		}
		if err := p.Print(e); err != nil {
			t.Fatalf("print: %v", err)
		}
	}
	if e, ok := r.Rest(); ok {
		_ = p.Print(e)
	}
	if err := p.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return out.String(), errOut.String()
}

func TestWriter_Format(t *testing.T) {
	var file strings.Builder
	w := newWriter(&file)
	out, errOut := w.Stream(Stdout), w.Stream(Stderr)

	write(t, out, "one\ntwo\n") // 한 번에 받은 줄들은 시각이 같다
	write(t, errOut, "oops\n")
	write(t, out, "/ # ") // 줄바꿈이 없어도 바로 남긴다
	write(t, out, "ls\r\n\n")
	write(t, out, "")

	want := strings.Join([]string{
		"2026-12-22T09:15:30.120000000Z stdout F one",
		"2026-12-22T09:15:30.120000000Z stdout F two",
		"2026-12-22T09:15:31.120000000Z stderr F oops",
		"2026-12-22T09:15:32.120000000Z stdout P / # ",
		"2026-12-22T09:15:33.120000000Z stdout F ls\r",
		"2026-12-22T09:15:33.120000000Z stdout F ",
		"",
	}, "\n")
	if file.String() != want {
		t.Fatalf("log =\n%s\nwant\n%s", file.String(), want)
	}
}

func TestPrinter_RestoresOutput(t *testing.T) {
	var file strings.Builder
	w := newWriter(&file)
	write(t, w.Stream(Stdout), "one\n/ # ")
	write(t, w.Stream(Stderr), "oops\n")
	write(t, w.Stream(Stdout), "ls\nend without newline")

	out, errOut := show(t, file.String(), false)
	if out != "one\n/ # ls\nend without newline" || errOut != "oops\n" {
		t.Fatalf("stdout = %q, stderr = %q", out, errOut)
	}

	// 시각은 줄이 시작할 때 한 번만 붙는다
	out, errOut = show(t, file.String(), true)
	want := "2026-12-22T09:15:30.120000000Z one\n2026-12-22T09:15:30.120000000Z / # ls\n2026-12-22T09:15:32.120000000Z end without newline"
	if out != want || errOut != "2026-12-22T09:15:31.120000000Z oops\n" {
		t.Fatalf("stdout = %q, stderr = %q", out, errOut)
	}
}

// 표준 출력과 표준 에러가 같은 터미널이면 기록된 순서대로 보인다
func TestPrinter_KeepsOrderAcrossStreams(t *testing.T) {
	var screen bytes.Buffer
	p := NewPrinter(&screen, &screen, false)
	for i, s := range []Stream{Stdout, Stderr, Stdout, Stderr} {
		if err := p.Print(Entry{Stream: s, Text: fmt.Append(nil, i)}); err != nil {
			t.Fatalf("print: %v", err)
		}
	}
	if err := p.Flush(); err != nil || screen.String() != "0\n1\n2\n3\n" {
		t.Fatalf("screen = %q, %v", screen.String(), err)
	}
}

// 어떤 바이트를 어떻게 잘라서 받아도 출처별로 원래 출력이 그대로 나온다
func TestRoundTrip_ArbitraryOutput(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var file bytes.Buffer
		w := NewWriter(&file)
		want := map[Stream][]byte{}
		for range rnd.IntN(20) {
			const alphabet = "\n\r\x00\xff aZ" // 줄바꿈과 공백이 자주 나오게 한다
			chunk := make([]byte, rnd.IntN(200))
			for i := range chunk {
				chunk[i] = alphabet[rnd.IntN(len(alphabet))]
			}
			s := []Stream{Stdout, Stderr}[rnd.IntN(2)]
			write(t, w.Stream(s), string(chunk))
			want[s] = append(want[s], chunk...)
		}
		out, errOut := show(t, file.String(), false)
		if out != string(want[Stdout]) || errOut != string(want[Stderr]) {
			t.Fatalf("stdout = %q, want %q\nstderr = %q, want %q", out, want[Stdout], errOut, want[Stderr])
		}
	}
}

// 두 출처가 동시에 써도 줄이 섞이지 않는다 (-race로도 확인한다)
func TestWriter_ConcurrentStreams(t *testing.T) {
	var file bytes.Buffer
	w := NewWriter(&file)
	const lines = 500
	var wg sync.WaitGroup
	for _, s := range []Stream{Stdout, Stderr} {
		wg.Go(func() {
			for i := range lines {
				_, _ = fmt.Fprintf(w.Stream(s), "%s-%d\n", s, i)
			}
		})
	}
	wg.Wait()

	out, errOut := show(t, file.String(), false)
	for s, got := range map[Stream]string{Stdout: out, Stderr: errOut} {
		var want strings.Builder
		for i := range lines {
			_, _ = fmt.Fprintf(&want, "%s-%d\n", s, i)
		}
		if got != want.String() {
			t.Errorf("%s lines are mixed up or lost", s)
		}
	}
}

// fullDisk : room 바이트까지만 쓸 수 있는 파일
type fullDisk struct {
	bytes.Buffer
	room int
}

func (f *fullDisk) Write(p []byte) (int, error) {
	n := min(len(p), f.room)
	f.room -= n
	f.Buffer.Write(p[:n])
	if n < len(p) {
		return n, errors.New("no space left on device")
	}
	return n, nil
}

// 줄을 쓰다가 디스크가 가득 차도, 공간이 생긴 뒤의 줄은 온전하게 읽힌다
func TestWriter_RecoversAfterFailedWrite(t *testing.T) {
	file := &fullDisk{room: 60}
	out := newWriter(file).Stream(Stdout)
	write(t, out, "ok\n")
	if _, err := io.WriteString(out, "this line does not fit\n"); err == nil {
		t.Fatal("the failure must be reported")
	}
	if _, err := io.WriteString(out, "neither does this\n"); err == nil {
		t.Fatal("the failure must be reported")
	}
	file.room = 1000
	write(t, out, "after\n")

	got, _ := show(t, file.String(), false)
	if !strings.HasPrefix(got, "ok\n") || !strings.HasSuffix(got, "\nafter\n") {
		t.Fatalf("output = %q", got)
	}
}

// 쓰는 중인 파일을 따라 읽는다: 줄이 다 쓰일 때까지 기다렸다가 온전한 항목으로 돌려준다
func TestReader_FollowsGrowingFile(t *testing.T) {
	var file bytes.Buffer
	r := NewReader(&file)
	next := func() string {
		e, err := r.Next()
		if err != nil {
			return err.Error()
		}
		return string(e.Text)
	}

	file.WriteString("2026-12-22T09:15:30.120000000Z stdout F first\n2026-12-22T09:15:31.12")
	if a, b, c := next(), next(), next(); a != "first" || b != "EOF" || c != "EOF" {
		t.Fatalf("got %q, %q, %q", a, b, c)
	}
	file.WriteString("0000000Z stderr F second\n")
	e, err := r.Next()
	if err != nil || string(e.Text) != "second" || e.Stream != Stderr || e.Time.Second() != 31 {
		t.Fatalf("entry = %+v, %v", e, err)
	}
	if _, ok := r.Rest(); ok {
		t.Fatal("nothing should be left")
	}
}

// 버퍼보다 긴 줄도 한 항목이다
func TestReader_LongLine(t *testing.T) {
	var file bytes.Buffer
	long := strings.Repeat("x", 300_000)
	write(t, NewWriter(&file).Stream(Stdout), long+"\nnext\n")
	if out, _ := show(t, file.String(), false); out != long+"\nnext\n" {
		t.Fatalf("got %d bytes", len(out))
	}
}

// 이 형식이 아닌 줄(예전 버전의 로그)도 버리지 않고 보여 준다. 시각은 알 수 없으므로 붙이지 않는다.
func TestReader_KeepsUnknownLines(t *testing.T) {
	log := "plain text\n2026-12-22T09:15:30Z stdout X wrong tag\n2026-12-22T09:15:30Z other F wrong stream\nnot-a-time stdout F text\n\n/ # "
	if out, errOut := show(t, log, true); out != log || errOut != "" {
		t.Fatalf("stdout = %q, stderr = %q", out, errOut)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestPrinter_ReportsWriteFailure(t *testing.T) {
	p := NewPrinter(brokenWriter{}, io.Discard, false)
	entry := Entry{Stream: Stdout, Text: bytes.Repeat([]byte("x"), 10_000)}
	if err := p.Print(entry); err == nil {
		t.Fatal("a failed write must stop the output")
	}
}
