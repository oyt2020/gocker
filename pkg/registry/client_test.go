package registry_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/registry"
	"github.com/oyt2020/gocker/pkg/registry/registrytest"
)

func newFake(t *testing.T) (*registrytest.Server, *registry.Client, registry.Repository) {
	t.Helper()
	srv := registrytest.New(t)
	return srv, registry.NewClient(srv.Transport()), registry.Repository{Domain: srv.Domain(), Name: "library/app"}
}

func linuxImage() ocispec.Image {
	return ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"}}
}

func TestManifest_ByTagAndDigestReusesToken(t *testing.T) {
	srv, c, repo := newFake(t)
	want, _ := srv.AddImage(t, repo.Name, "latest", linuxImage(), []byte("layer"))

	for _, ref := range []string{"latest", want.Digest.String()} {
		got, body, err := c.Manifest(context.Background(), repo, ref)
		if err != nil {
			t.Fatalf("manifest %s: %v", ref, err)
		}
		if got.Digest != want.Digest || got.MediaType != want.MediaType || got.Size != int64(len(body)) {
			t.Errorf("manifest %s: got %+v, want %+v", ref, got, want)
		}
	}
	if n := srv.TokenCount(); n != 1 {
		t.Errorf("token should be requested once and reused, got %d", n)
	}
}

func TestManifest_RenewsExpiredToken(t *testing.T) {
	srv, c, repo := newFake(t)
	srv.AddImage(t, repo.Name, "latest", linuxImage(), []byte("layer"))

	if _, _, err := c.Manifest(context.Background(), repo, "latest"); err != nil {
		t.Fatalf("first request: %v", err)
	}
	srv.ExpireTokens()
	if _, _, err := c.Manifest(context.Background(), repo, "latest"); err != nil {
		t.Fatalf("request after expiry should get a new token: %v", err)
	}
	if n := srv.TokenCount(); n != 2 {
		t.Errorf("got %d tokens, want 2", n)
	}
}

func TestManifest_RejectsWrongContentForDigest(t *testing.T) {
	other := digest.FromString("something else")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"schemaVersion":2}`)
	}))
	defer srv.Close()
	c := registry.NewClient(srv.Client().Transport)
	repo := registry.Repository{Domain: strings.TrimPrefix(srv.URL, "https://"), Name: "app"}

	for _, ref := range []string{other.String(), "sha256:not-a-digest", "md5:" + strings.Repeat("a", 32)} {
		if _, _, err := c.Manifest(context.Background(), repo, ref); err == nil {
			t.Errorf("%s: content that does not match the digest must be rejected", ref)
		}
	}
}

// 토큰은 레지스트리에만 보내야 한다. blob을 내주는 CDN은 다른 회사의 서버일 수 있다.
func TestBlob_FollowsRedirectWithoutToken(t *testing.T) {
	srv, c, repo := newFake(t)
	desc := srv.AddBlob(ocispec.MediaTypeImageLayer, []byte("layer content"))

	rc, err := c.Blob(context.Background(), repo, desc)
	if err != nil {
		t.Fatalf("blob: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != "layer content" {
		t.Fatalf("got %q (err=%v)", got, err)
	}
	if auth := srv.CDNAuth(); len(auth) != 1 || auth[0] != "" {
		t.Errorf("token leaked to the CDN: %q", auth)
	}
}

func TestBlob_RefusesPlainHTTPRedirect(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the plain http server must not be contacted")
	}))
	defer plain.Close()
	srv := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusTemporaryRedirect))
	defer srv.Close()

	c := registry.NewClient(srv.Client().Transport)
	repo := registry.Repository{Domain: strings.TrimPrefix(srv.URL, "https://"), Name: "app"}
	if _, err := c.Blob(context.Background(), repo, ocispec.Descriptor{Digest: digest.FromString("x")}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestErrorsAreClassified(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusNotFound, registry.ErrNotFound},
		{http.StatusForbidden, registry.ErrDenied},
		{http.StatusTooManyRequests, registry.ErrRateLimited},
	}
	for _, c := range cases {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			srv, client, repo := newFake(t)
			srv.FailWith(c.status)
			if _, _, err := client.Manifest(context.Background(), repo, "latest"); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}

	t.Run("unknown tag", func(t *testing.T) {
		_, client, repo := newFake(t)
		if _, _, err := client.Manifest(context.Background(), repo, "nope"); !errors.Is(err, registry.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		_, client, repo := newFake(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := client.Manifest(ctx, repo, "latest"); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})
}

// 익명으로 토큰을 받을 수 없는 레지스트리(로그인 필요, 안전하지 않은 토큰 주소)는 거부한다
func TestUnsupportedChallenges(t *testing.T) {
	cases := map[string]struct {
		challenge  string
		wantDenied bool
	}{
		"basic auth":       {`Basic realm="private"`, true},
		"no challenge":     {"", true},
		"plain http realm": {`Bearer realm="http://127.0.0.1:1/token",service="x"`, false},
		"no realm":         {`Bearer service="x"`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.challenge != "" {
					w.Header().Set("WWW-Authenticate", tc.challenge)
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()
			c := registry.NewClient(srv.Client().Transport)
			repo := registry.Repository{Domain: strings.TrimPrefix(srv.URL, "https://"), Name: "app"}
			_, _, err := c.Manifest(context.Background(), repo, "latest")
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := errors.Is(err, registry.ErrDenied); got != tc.wantDenied {
				t.Errorf("ErrDenied=%v, want %v (err: %v)", got, tc.wantDenied, err)
			}
		})
	}
}

// 레지스트리가 보낸 문구에 든 제어 문자가 그대로 터미널에 출력되면 안 된다
func TestErrorMessageEscapesControlCharacters(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"errors":[{"code":"X","message":"\u001b[2Jcleared"}]}`)
	}))
	defer srv.Close()
	c := registry.NewClient(srv.Client().Transport)
	_, _, err := c.Manifest(context.Background(), registry.Repository{Domain: strings.TrimPrefix(srv.URL, "https://"), Name: "app"}, "latest")
	if err == nil || strings.ContainsRune(err.Error(), '\x1b') {
		t.Fatalf("control characters must be escaped: %q", err)
	}
}
