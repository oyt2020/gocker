// Package logs 컨테이너 로그 파일(container.log)의 형식을 정한다. shim이 쓰고 `gocker logs`가 읽는다.
//
// 컨테이너가 출력한 한 줄이 파일의 한 줄이고, 앞에 시각과 출처가 붙는다. 쿠버네티스가 컨테이너 런타임에 요구하는 형식(CRI)과 같다.
//
//	2026-12-22T09:15:30.123456789Z stdout F hello
//
// 시각은 shim이 출력을 읽은 때이고 UTC다. 세 번째 칸은 F(줄이 끝남) 또는 P(줄이 아직 끝나지 않음)다. 셸 프롬프트나 진행률처럼
// 줄바꿈 없이 나온 출력도 기다리지 않고 P로 저장하고, 나머지는 같은 출처의 다음 항목으로 이어진다.
package logs

import (
	"bytes"
	"io"
	"sync"
	"time"
)

// Stream 출력의 출처
type Stream string

const (
	Stdout Stream = "stdout"
	Stderr Stream = "stderr"
)

const (
	// timeFormat 자릿수를 고정한 RFC 3339. 문자열로 비교해도 시간순이 된다
	timeFormat = "2006-01-02T15:04:05.000000000Z07:00"

	tagFull    = "F"
	tagPartial = "P"
)

// Entry 로그 파일의 한 줄
type Entry struct {
	Time    time.Time // 알 수 없으면 0이다 (parse 참고)
	Stream  Stream
	Partial bool   // 출력한 줄이 아직 끝나지 않았다. 같은 출처의 다음 항목이 이어진다
	Text    []byte // 줄바꿈은 들어 있지 않다
}

// Writer : 여러 출처의 출력을 로그 파일 하나에 쓴다
type Writer struct {
	mu   sync.Mutex
	file io.Writer
	buf  []byte
	torn bool // 앞의 쓰기가 줄 중간에서 실패했다 (디스크가 가득 참 등)
	now  func() time.Time
}

// NewWriter : 이어 쓰기(O_APPEND)로 연 file에 기록하는 Writer 생성
func NewWriter(file io.Writer) *Writer {
	return &Writer{file: file, now: time.Now}
}

// Stream : s에서 나온 출력을 받는 io.Writer. 한 번에 받은 내용에는 같은 시각을 붙인다.
func (w *Writer) Stream(s Stream) io.Writer {
	return streamWriter{w, s}
}

type streamWriter struct {
	log    *Writer
	stream Stream
}

func (s streamWriter) Write(p []byte) (int, error) {
	w := s.log
	w.mu.Lock()
	defer w.mu.Unlock()

	prefix := w.now().UTC().Format(timeFormat) + " " + string(s.stream) + " "
	w.buf = w.buf[:0]
	if w.torn {
		w.buf = append(w.buf, '\n') // 끊긴 줄에 이어 붙이면 두 줄 모두 읽을 수 없게 된다
	}
	for rest := p; len(rest) > 0; {
		line, tail, ended := bytes.Cut(rest, []byte{'\n'})
		tag := tagPartial
		if ended {
			tag = tagFull
		}
		w.buf = append(w.buf, prefix...)
		w.buf = append(w.buf, tag...)
		w.buf = append(w.buf, ' ')
		w.buf = append(w.buf, line...)
		w.buf = append(w.buf, '\n')
		rest = tail
	}

	// 한 번에 쓴다. 읽는 쪽이 줄 중간까지만 보는 순간을 줄이고, 출처가 다른 줄이 섞이지 않는다.
	n, err := w.file.Write(w.buf)
	if n > 0 {
		w.torn = w.buf[n-1] != '\n'
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// parse : 파일의 한 줄(줄바꿈 제외)을 해석한다. 이 형식이 아니면(형식을 정하기 전 버전의 로그, 쓰다가 끊긴 줄) 버리지 않고
// 시각을 알 수 없는 표준 출력으로 본다.
func parse(line []byte) Entry {
	stamp, rest, _ := bytes.Cut(line, []byte{' '})
	stream, rest, _ := bytes.Cut(rest, []byte{' '})
	tag, text, ok := bytes.Cut(rest, []byte{' '})

	e := Entry{Stream: Stream(stream), Partial: string(tag) == tagPartial, Text: text}
	validTag := e.Partial || string(tag) == tagFull
	validStream := e.Stream == Stdout || e.Stream == Stderr
	if ok && validTag && validStream {
		var err error
		if e.Time, err = time.Parse(time.RFC3339Nano, string(stamp)); err == nil {
			return e
		}
	}
	return Entry{Stream: Stdout, Text: line}
}
