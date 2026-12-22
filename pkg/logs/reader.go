package logs

import (
	"bufio"
	"errors"
	"io"
)

// Reader : 로그 파일을 앞에서부터 한 항목씩 읽는다. 다른 프로세스가 쓰고 있는 파일이어도 된다.
type Reader struct {
	file *bufio.Reader
	line []byte
	done bool // line을 이미 돌려주었다
}

// NewReader : Reader 생성
func NewReader(file io.Reader) *Reader {
	return &Reader{file: bufio.NewReader(file)}
}

// Next : 다음 항목을 반환한다. Text는 다음에 Next를 부르기 전까지만 유효하다.
// 지금까지 쓰인 것을 모두 읽었으면 io.EOF를 반환한다. 그 뒤에 더 쓰이면 다시 불러 이어서 읽을 수 있다.
func (r *Reader) Next() (Entry, error) {
	if r.done {
		r.line, r.done = r.line[:0], false
	}
	for {
		chunk, err := r.file.ReadSlice('\n')
		r.line = append(r.line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return Entry{}, err // 아직 다 쓰이지 않은 줄은 line에 남아 있다
		}
		r.done = true
		return parse(r.line[:len(r.line)-1]), nil
	}
}

// Rest : 줄바꿈까지 쓰이지 못한 마지막 줄을 반환한다. 쓰던 프로세스가 죽어 더 쓰일 일이 없을 때 부른다.
func (r *Reader) Rest() (Entry, bool) {
	if r.done || len(r.line) == 0 {
		return Entry{}, false
	}
	r.done = true
	e := parse(r.line)
	e.Partial = true // 뒷부분이 더 있었을 수 있다
	return e, true
}

// Printer : 로그 항목을 컨테이너가 내보낸 모양으로 되돌려 출력한다
type Printer struct {
	stdout, stderr *bufio.Writer
	timestamps     bool

	last    *bufio.Writer   // 마지막으로 쓴 곳
	midLine map[Stream]bool // 줄이 아직 끝나지 않은 출처
}

// NewPrinter : 출처에 따라 stdout과 stderr에 나눠 쓰는 Printer 생성. timestamps면 줄마다 앞에 시각을 붙인다.
func NewPrinter(stdout, stderr io.Writer, timestamps bool) *Printer {
	return &Printer{
		stdout:     bufio.NewWriter(stdout),
		stderr:     bufio.NewWriter(stderr),
		timestamps: timestamps,
		midLine:    make(map[Stream]bool),
	}
}

// Print : 항목 하나를 출력한다. 모아서 쓰므로 마지막에 Flush를 불러야 한다.
func (p *Printer) Print(e Entry) error {
	w := p.stdout
	if e.Stream == Stderr {
		w = p.stderr
	}
	if p.last != nil && p.last != w {
		// 둘이 같은 터미널일 수 있다. 쓰던 것을 먼저 내보내야 순서가 유지된다.
		if err := p.last.Flush(); err != nil {
			return err
		}
	}
	p.last = w

	if p.timestamps && !p.midLine[e.Stream] && !e.Time.IsZero() {
		_, _ = w.WriteString(e.Time.UTC().Format(timeFormat) + " ")
	}
	_, err := w.Write(e.Text) // 앞에서 난 에러도 여기서 함께 나온다
	if !e.Partial {
		err = w.WriteByte('\n')
	}
	p.midLine[e.Stream] = e.Partial
	return err
}

// Flush : 모아 둔 출력을 내보낸다
func (p *Printer) Flush() error {
	return errors.Join(p.stdout.Flush(), p.stderr.Flush())
}
