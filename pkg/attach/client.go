package attach

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
)

// ErrDisconnected 컨테이너가 끝났다는 알림 없이 연결이 끊겼다. shim이 죽었거나, 출력을 오래 받아 가지 않아 shim이 끊은 것이다.
var ErrDisconnected = errors.New("disconnected from the container")

// Client : shim에 붙은 연결. Terminal로 쓰면 컨테이너의 가상 터미널에 입력하고 크기를 바꾼다.
type Client struct {
	conn net.Conn
}

// Dial : shim이 path에 연 소켓에 접속한다. 소켓이 없으면 os.ErrNotExist, shim이 죽었으면 ECONNREFUSED를 감싼 에러를 반환한다.
func Dial(path string) (*Client, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, fmt.Errorf("connect to attach socket: %w", err)
	}
	return &Client{conn}, nil
}

// Write : 키 입력을 보낸다
func (c *Client) Write(p []byte) (int, error) {
	if _, err := c.conn.Write(appendMessage(nil, kindInput, p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Resize : 터미널의 크기를 보낸다. 처음 보내면 컨테이너의 프로그램이 화면을 다시 그린다.
func (c *Client) Resize(size Size) error {
	content := binary.BigEndian.AppendUint16(nil, size.Cols)
	content = binary.BigEndian.AppendUint16(content, size.Rows)
	_, err := c.conn.Write(appendMessage(nil, kindSize, content))
	return err
}

// CopyOutput : 컨테이너가 끝날 때까지 출력을 받아 쓰고, 컨테이너의 종료 코드를 반환한다
func (c *Client) CopyOutput(stdout, stderr io.Writer) (exitCode int, err error) {
	messages := newMessageReader(c.conn)
	for {
		k, content, err := messages.next()
		if err != nil {
			return 0, fmt.Errorf("%w: %w", ErrDisconnected, err)
		}
		switch {
		case k == kindStdout:
			_, err = stdout.Write(content)
		case k == kindStderr:
			_, err = stderr.Write(content)
		case k == kindExit && len(content) == 4:
			return int(binary.BigEndian.Uint32(content)), nil
		}
		if err != nil {
			return 0, fmt.Errorf("write container output: %w", err)
		}
	}
}

// Close : 연결을 끊는다. 컨테이너에는 영향이 없다.
func (c *Client) Close() error {
	return c.conn.Close()
}
