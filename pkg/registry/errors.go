package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

var (
	// ErrNotFound 요청한 이미지(태그, digest)가 레지스트리에 없다
	ErrNotFound = errors.New("not found in registry")
	// ErrDenied 익명으로는 접근할 수 없다. 비공개 이미지이거나, 저장소가 아예 없는 경우다.
	// (Docker Hub는 저장소의 존재를 숨기려고 없는 저장소에도 이 응답을 준다)
	ErrDenied = errors.New("access denied by registry")
	// ErrRateLimited 레지스트리의 요청 횟수 제한에 걸렸다
	ErrRateLimited = errors.New("rate limited by registry")
)

// maxErrorBody 에러 응답 본문에서 읽을 최대 크기
const maxErrorBody = 64 << 10

// statusError : 200이 아닌 응답을 에러로 바꾼다. 본문을 읽지만 닫지는 않는다 (호출자 책임).
func statusError(resp *http.Response) error {
	var kind error
	switch resp.StatusCode {
	case http.StatusNotFound:
		kind = ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		kind = ErrDenied
	case http.StatusTooManyRequests:
		kind = ErrRateLimited
	default:
		kind = errors.New("unexpected response from registry")
	}

	// 레지스트리가 보낸 문구는 신뢰할 수 없는 입력이다. 제어 문자가 터미널로 나가지 않도록 %q로 감싼다.
	var body struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if json.Unmarshal(data, &body) == nil && len(body.Errors) > 0 {
		return fmt.Errorf("%w (HTTP %d, %q)", kind, resp.StatusCode, body.Errors[0].Code+": "+body.Errors[0].Message)
	}
	return fmt.Errorf("%w (HTTP %d)", kind, resp.StatusCode)
}
