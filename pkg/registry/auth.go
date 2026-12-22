package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxTokenBody 토큰 응답 본문에서 읽을 최대 크기
const maxTokenBody = 1 << 20

// fetchToken : 401 응답이 알려 준 주소에서 익명 토큰을 발급받는다.
//
// 토큰 발급 주소와 범위는 레지스트리마다 다르므로 코드에 고정하지 않고 WWW-Authenticate 헤더를 따른다.
func (c *Client) fetchToken(ctx context.Context, repo Repository, challenges []string) (string, error) {
	params, ok := bearerChallenge(challenges)
	if !ok {
		return "", fmt.Errorf("%w: registry requires a login", ErrDenied)
	}

	u, err := url.Parse(params["realm"])
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("invalid token address %q", params["realm"])
	}
	q := u.Query()
	if service := params["service"]; service != "" {
		q.Set("service", service)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + repo.Name + ":pull"
	}
	q.Set("scope", scope)
	u.RawQuery = q.Encode()

	resp, err := c.send(ctx, u.String(), nil, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", statusError(resp)
	}

	// 같은 값을 레지스트리에 따라 token 또는 access_token으로 준다
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBody)).Decode(&body); err != nil {
		return "", fmt.Errorf("decode token response: %w", err)
	}
	if body.Token != "" {
		return body.Token, nil
	}
	if body.AccessToken != "" {
		return body.AccessToken, nil
	}
	return "", fmt.Errorf("token response from %s has no token", u.Host)
}

// bearerChallenge : WWW-Authenticate 헤더들 중 Bearer 방식의 매개변수를 찾는다
func bearerChallenge(headers []string) (params map[string]string, ok bool) {
	for _, h := range headers {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
		if strings.EqualFold(scheme, "Bearer") {
			return parseChallengeParams(rest), true
		}
	}
	return nil, false
}

// parseChallengeParams : `realm="https://...",service="..."` 형태를 읽는다.
// 따옴표 안에는 쉼표가 들어갈 수 있으므로(예: scope="repository:a:pull,push") 쉼표로 자르지 않는다.
func parseChallengeParams(s string) map[string]string {
	params := make(map[string]string)
	for {
		s = strings.TrimLeft(s, " \t,")
		key, rest, found := strings.Cut(s, "=")
		if !found {
			return params
		}
		key = strings.ToLower(strings.TrimSpace(key))

		var value string
		if quoted, isQuoted := strings.CutPrefix(strings.TrimLeft(rest, " \t"), `"`); isQuoted {
			value, s, _ = strings.Cut(quoted, `"`)
		} else {
			value, s, _ = strings.Cut(rest, ",")
			value = strings.TrimSpace(value)
		}
		params[key] = value
	}
}
