// Package registry OCI Distribution API로 레지스트리에서 이미지의 매니페스트와 blob을 읽는다.
// 공개 이미지만 다룬다: 익명 토큰만 쓰며, 로그인과 push는 지원하지 않는다.
package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Docker가 OCI 표준 이전에 정한 미디어 타입. 구조는 OCI와 같고 이름만 다르며, 지금도 많은 이미지가 쓴다.
const (
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
)

const (
	dockerHubDomain = "docker.io"
	dockerHubHost   = "registry-1.docker.io" // Docker Hub는 이미지 이름의 도메인과 API 서버 주소가 다르다

	userAgent             = "gocker"
	maxManifestSize       = 8 << 20 // 매니페스트는 메모리에 읽으므로 크기를 제한한다
	maxRedirects          = 10
	responseHeaderTimeout = 30 * time.Second
)

var manifestTypes = []string{
	ocispec.MediaTypeImageIndex,
	MediaTypeDockerManifestList,
	ocispec.MediaTypeImageManifest,
	MediaTypeDockerManifest,
}

// Repository 레지스트리 안의 저장소 하나
type Repository struct {
	Domain string // 이미지 이름의 도메인 (예: docker.io, ghcr.io, localhost:5000)
	Name   string // 도메인을 뺀 이름 (예: library/nginx)
}

func (r Repository) String() string { return r.Domain + "/" + r.Name }

// host : API 요청을 보낼 서버 주소
func (r Repository) host() string {
	if r.Domain == dockerHubDomain {
		return dockerHubHost
	}
	return r.Domain
}

// Client 레지스트리 클라이언트. 저장소별 토큰을 기억하며, 여러 고루틴에서 함께 쓸 수 있다.
type Client struct {
	http *http.Client

	mu     sync.Mutex
	tokens map[Repository]string
}

// NewClient : Client 생성. transport가 nil이면 기본 구현을 쓴다.
func NewClient(transport http.RoundTripper) *Client {
	if transport == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = responseHeaderTimeout
		// 받은 바이트 그대로의 해시를 검증해야 하므로, 전송 과정의 압축을 자동으로 풀지 못하게 한다
		t.DisableCompression = true
		transport = t
	}
	return &Client{
		http:   &http.Client{Transport: transport, CheckRedirect: checkRedirect},
		tokens: make(map[Repository]string),
	}
}

// checkRedirect : blob은 보통 CDN으로 리다이렉트된다. 암호화되지 않은 주소로는 따라가지 않는다.
//
// 토큰은 처음 요청한 서버에만 보낸다. net/http는 하위 도메인이나 포트만 다른 서버로 이동할 때는
// Authorization 헤더를 그대로 전달하므로 직접 뺀다.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to non-https address %s", req.URL.Host)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Host != via[0].URL.Host {
		req.Header.Del("Authorization")
	}
	return nil
}

// Manifest : 태그 또는 digest로 매니페스트(또는 플랫폼별 매니페스트 목록인 index)를 읽는다.
// digest로 요청하면 본문이 그 digest와 일치하는지 검증한다. 반환하는 Descriptor의 digest는 항상 본문에서 계산한 값이다.
func (c *Client) Manifest(ctx context.Context, repo Repository, ref string) (ocispec.Descriptor, []byte, error) {
	fail := func(err error) (ocispec.Descriptor, []byte, error) {
		return ocispec.Descriptor{}, nil, fmt.Errorf("get manifest %s (%s): %w", repo, ref, err)
	}

	resp, err := c.get(ctx, repo, "manifests/"+ref, manifestTypes)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize+1))
	if err != nil {
		return fail(err)
	}
	if len(body) > maxManifestSize {
		return fail(fmt.Errorf("manifest is larger than %d bytes", maxManifestSize))
	}

	actual := digest.FromBytes(body)
	if strings.Contains(ref, ":") { // 태그에는 ':'이 들어갈 수 없으므로 digest로 요청한 것이다
		want, err := digest.Parse(ref)
		if err != nil {
			return fail(err)
		}
		// 요청한 digest의 알고리즘(sha256, sha512)으로 다시 계산해 비교한다
		if actual = want.Algorithm().FromBytes(body); actual != want {
			return fail(fmt.Errorf("digest mismatch: got %s", actual))
		}
	}

	mediaType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return ocispec.Descriptor{
		MediaType: strings.TrimSpace(mediaType),
		Digest:    actual,
		Size:      int64(len(body)),
	}, body, nil
}

// Blob : 레이어나 이미지 설정의 내용을 읽는 스트림을 연다. 닫을 책임은 호출자에게 있다.
// 내용은 검증하지 않은 상태이므로, 호출자가 desc의 크기와 digest를 확인해야 한다.
func (c *Client) Blob(ctx context.Context, repo Repository, desc ocispec.Descriptor) (io.ReadCloser, error) {
	resp, err := c.get(ctx, repo, "blobs/"+desc.Digest.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("get blob %s (%s): %w", repo, desc.Digest, err)
	}
	return resp.Body, nil
}

// get : 저장소 API에 GET 요청을 보낸다. 401이 오면 토큰을 발급받아 한 번만 다시 시도한다.
// 토큰은 몇 분 만에 만료되므로, 기억해 둔 토큰이 거부된 경우에도 같은 경로로 새로 발급받는다.
func (c *Client) get(ctx context.Context, repo Repository, path string, accept []string) (*http.Response, error) {
	u := url.URL{Scheme: "https", Host: repo.host(), Path: "/v2/" + repo.Name + "/" + path}

	resp, err := c.send(ctx, u.String(), accept, c.token(repo))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenges := resp.Header.Values("WWW-Authenticate")
		_ = resp.Body.Close()

		token, err := c.fetchToken(ctx, repo, challenges)
		if err != nil {
			return nil, fmt.Errorf("get anonymous token: %w", err)
		}
		c.setToken(repo, token)

		if resp, err = c.send(ctx, u.String(), accept, token); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, statusError(resp)
	}
	return resp, nil
}

func (c *Client) send(ctx context.Context, address string, accept []string, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	for _, a := range accept {
		req.Header.Add("Accept", a)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// net/http의 에러에는 서명된 CDN 주소 같은 긴 URL이 통째로 들어 있어, 원인만 남긴다
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("request to %s: %w", req.URL.Host, urlErr.Err)
		}
		return nil, err
	}
	return resp, nil
}

func (c *Client) token(repo Repository) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[repo]
}

func (c *Client) setToken(repo Repository, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[repo] = token
}
