// Package attach 실행 중인 백그라운드 컨테이너에 다른 gocker 프로세스가 붙는 통로.
//
// 컨테이너의 입출력은 shim만 쥐고 있다. 그래서 shim이 유닉스 소켓을 열어 두고(Server) `gocker attach`가 접속한다(Client).
// 여러 명이 동시에 붙을 수 있다. 모두 같은 출력을 보고, 가상 터미널이 있으면 같은 터미널에 입력한다.
//
// 소켓 하나로 종류가 다른 내용을 주고받는데 소켓은 내용의 경계를 지켜 주지 않으므로, 메시지마다 앞에 종류와 길이를 붙인다.
//
//	종류 (1바이트) | 내용의 길이 (4바이트, big endian) | 내용
//
// gocker attach는 키 입력과 터미널 크기를 보내고, shim은 표준 출력과 표준 에러를 보내다가 마지막에 종료 코드를 보낸다.
package attach

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
)

// kind 메시지의 종류. 모르는 종류는 무시한다.
type kind byte

const (
	// gocker attach → shim
	kindInput kind = 'I' // 키 입력
	kindSize  kind = 'S' // 터미널의 크기: 열과 행이 2바이트씩

	// shim → gocker attach
	kindStdout kind = 'O'
	kindStderr kind = 'E'
	kindExit   kind = 'X' // 컨테이너의 종료 코드: 4바이트. 마지막 메시지다
)

const (
	headerSize = 5
	// maxContent 받아들일 내용의 최대 길이. 보내는 쪽은 한 번에 32KB까지만 읽어 보내므로, 이보다 길면 이 형식이 아니다.
	maxContent = 1 << 20
)

// Size 터미널의 크기 (글자 수)
type Size struct{ Cols, Rows uint16 }

// Terminal 가상 터미널의 사용자 쪽. 쓴 것은 키 입력이 된다.
type Terminal interface {
	io.Writer
	Resize(Size) error
}

// appendMessage : buf 뒤에 메시지 하나를 붙인다. 여러 고루틴이 같은 소켓에 보내므로, 만든 메시지는 한 번의 Write로 보내야 섞이지 않는다.
func appendMessage(buf []byte, k kind, content []byte) []byte {
	buf = append(buf, byte(k))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(content)))
	return append(buf, content...)
}

// messageReader : 메시지를 하나씩 읽는다
type messageReader struct {
	src     *bufio.Reader
	content []byte
}

func newMessageReader(src io.Reader) *messageReader {
	return &messageReader{src: bufio.NewReaderSize(src, 32*1024)}
}

// next : 다음 메시지를 반환한다. content는 다음에 next를 부르기 전까지만 유효하다.
func (r *messageReader) next() (k kind, content []byte, err error) {
	var header [headerSize]byte
	if _, err := io.ReadFull(r.src, header[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > maxContent {
		return 0, nil, fmt.Errorf("invalid attach message of %d bytes", size)
	}
	r.content = slices.Grow(r.content[:0], int(size))[:size]
	_, err = io.ReadFull(r.src, r.content)
	return kind(header[0]), r.content, err
}
