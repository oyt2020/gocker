// Package registrytest 테스트용 가짜 레지스트리. 실제 레지스트리처럼 익명 토큰을 요구하고 blob을 별도 서버(CDN)로 리다이렉트한다.
package registrytest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type manifest struct {
	mediaType string
	body      []byte
}

// Server 가짜 레지스트리와 CDN
type Server struct {
	registry *httptest.Server
	cdn      *httptest.Server

	mu         sync.Mutex
	manifests  map[string]manifest // "<저장소>/<태그 또는 digest>"
	blobs      map[digest.Digest][]byte
	requests   []string          // "registry /v2/...", "cdn /...", "token"
	cdnAuth    []string          // CDN이 받은 Authorization 헤더
	tokens     map[string]string // 유효한 토큰 → 허용된 범위 (저장소마다 따로 발급한다)
	tokenCount int
	status     int // 0이 아니면 레지스트리가 모든 요청에 이 상태로 응답한다
}

// New : 서버를 띄운다. 테스트가 끝나면 자동으로 닫힌다.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{manifests: make(map[string]manifest), blobs: make(map[digest.Digest][]byte), tokens: make(map[string]string)}
	s.registry = httptest.NewTLSServer(http.HandlerFunc(s.serveRegistry))
	s.cdn = httptest.NewTLSServer(http.HandlerFunc(s.serveCDN))
	t.Cleanup(s.registry.Close)
	t.Cleanup(s.cdn.Close)
	return s
}

// Domain : 이미지 이름에 쓸 도메인 (예: 127.0.0.1:34567)
func (s *Server) Domain() string { return strings.TrimPrefix(s.registry.URL, "https://") }

// Transport : 이 서버의 인증서를 신뢰하는 HTTP 전송 계층
func (s *Server) Transport() http.RoundTripper { return s.registry.Client().Transport }

// ExpireTokens : 지금까지 발급한 토큰을 모두 무효로 만든다
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.tokens)
}

// FailWith : 레지스트리가 이후의 모든 요청에 status로 응답하게 한다 (0이면 해제)
func (s *Server) FailWith(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// TokenCount : 지금까지 발급한 토큰의 수
func (s *Server) TokenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokenCount
}

// CDNAuth : CDN이 요청마다 받은 Authorization 헤더 값
func (s *Server) CDNAuth() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cdnAuth...)
}

// Downloads : dgst의 blob을 실제로 내려받은 횟수
func (s *Server) Downloads(dgst digest.Digest) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if r == "cdn /"+dgst.String() {
			n++
		}
	}
	return n
}

// ReplaceBlob : digest는 그대로 두고 내용만 바꾼다 (전송 중 손상이나 변조를 흉내 낸다)
func (s *Server) ReplaceBlob(dgst digest.Digest, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobs[dgst] = data
}

// AddBlob : blob을 등록하고 descriptor를 반환한다
func (s *Server) AddBlob(mediaType string, data []byte) ocispec.Descriptor {
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
	s.ReplaceBlob(desc.Digest, data)
	return desc
}

// AddManifest : content를 JSON으로 바꿔 digest와 태그(비어 있지 않으면)로 등록한다
func (s *Server) AddManifest(t testing.TB, repo, tag, mediaType string, content any) ocispec.Descriptor {
	t.Helper()
	body, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(body), Size: int64(len(body))}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manifests[repo+"/"+desc.Digest.String()] = manifest{mediaType, body}
	if tag != "" {
		s.manifests[repo+"/"+tag] = manifest{mediaType, body}
	}
	return desc
}

// AddImage : 설정과 레이어로 이미지 하나를 등록한다. 반환하는 descriptor에는 platform이 들어 있어 index에 그대로 넣을 수 있다.
func (s *Server) AddImage(t testing.TB, repo, tag string, img ocispec.Image, layers ...[]byte) (ocispec.Descriptor, ocispec.Manifest) {
	t.Helper()
	m := ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest}
	img.RootFS = ocispec.RootFS{Type: "layers"}
	for _, l := range layers {
		m.Layers = append(m.Layers, s.AddBlob(ocispec.MediaTypeImageLayer, l))
		img.RootFS.DiffIDs = append(img.RootFS.DiffIDs, digest.FromBytes(l)) // 압축하지 않은 레이어는 digest와 diff ID가 같다
	}
	cfg, err := json.Marshal(img)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	m.Config = s.AddBlob(ocispec.MediaTypeImageConfig, cfg)

	desc := s.AddManifest(t, repo, tag, ocispec.MediaTypeImageManifest, m)
	desc.Platform = &ocispec.Platform{OS: img.OS, Architecture: img.Architecture, Variant: img.Variant}
	return desc, m
}

// AddIndex : 플랫폼별 매니페스트 목록을 등록한다
func (s *Server) AddIndex(t testing.TB, repo, tag string, manifests ...ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	return s.AddManifest(t, repo, tag, ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: manifests,
	})
}

func (s *Server) serveRegistry(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if r.URL.Path == "/token" {
		s.tokenCount++
		s.requests = append(s.requests, "token")
		token := fmt.Sprintf("token-%d", s.tokenCount)
		s.tokens[token] = r.URL.Query().Get("scope")
		_ = json.NewEncoder(w).Encode(map[string]string{"token": token})
		return
	}

	s.requests = append(s.requests, "registry "+r.URL.Path)
	if s.status != 0 {
		writeError(w, s.status, "FAKE", "forced status")
		return
	}
	repo, kind, ref, ok := splitPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	scope := "repository:" + repo + ":pull"
	if token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); s.tokens[token] != scope {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="fake",scope="%s"`, s.registry.URL, scope))
		writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}

	if kind == "blobs" {
		if _, ok := s.blobs[digest.Digest(ref)]; !ok {
			writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown")
			return
		}
		http.Redirect(w, r, s.cdn.URL+"/"+ref, http.StatusTemporaryRedirect)
		return
	}
	m, ok := s.manifests[repo+"/"+ref]
	if !ok {
		writeError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
		return
	}
	w.Header().Set("Content-Type", m.mediaType)
	_, _ = w.Write(m.body)
}

func (s *Server) serveCDN(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, "cdn "+r.URL.Path)
	s.cdnAuth = append(s.cdnAuth, r.Header.Get("Authorization"))
	data, ok := s.blobs[digest.Digest(strings.TrimPrefix(r.URL.Path, "/"))]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(data)
}

// splitPath : /v2/<저장소>/<manifests|blobs>/<ref> 를 나눈다 (저장소 이름에는 '/'가 들어갈 수 있다)
func splitPath(path string) (repo, kind, ref string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/v2/")
	if !ok {
		return "", "", "", false
	}
	for _, kind := range []string{"manifests", "blobs"} {
		if i := strings.LastIndex(rest, "/"+kind+"/"); i > 0 {
			return rest[:i], kind, rest[i+len(kind)+2:], true
		}
	}
	return "", "", "", false
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"errors":[{"code":%q,"message":%q}]}`, code, message)
}
