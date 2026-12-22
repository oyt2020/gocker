package image

import (
	"strings"
	"testing"

	"github.com/oyt2020/gocker/pkg/registry"
)

func TestParseReference(t *testing.T) {
	dgst := "sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		in, full, domain, repo, id string
	}{
		{"nginx", "docker.io/library/nginx:latest", "docker.io", "library/nginx", "latest"},
		{"nginx:1.27", "docker.io/library/nginx:1.27", "docker.io", "library/nginx", "1.27"},
		{"grafana/grafana", "docker.io/grafana/grafana:latest", "docker.io", "grafana/grafana", "latest"},
		{"index.docker.io/library/nginx", "docker.io/library/nginx:latest", "docker.io", "library/nginx", "latest"},
		{"ghcr.io/fluxcd/flux-cli:v2.3.0", "ghcr.io/fluxcd/flux-cli:v2.3.0", "ghcr.io", "fluxcd/flux-cli", "v2.3.0"},
		{"localhost:5000/app", "localhost:5000/app:latest", "localhost:5000", "app", "latest"},
		{"nginx@" + dgst, "docker.io/library/nginx@" + dgst, "docker.io", "library/nginx", dgst},
		{"nginx:1.27@" + dgst, "docker.io/library/nginx@" + dgst, "docker.io", "library/nginx", dgst},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			ref, err := ParseReference(c.in)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if ref.String() != c.full {
				t.Errorf("full name: got %s, want %s", ref, c.full)
			}
			if got, want := ref.repository(), (registry.Repository{Domain: c.domain, Name: c.repo}); got != want {
				t.Errorf("repository: got %+v, want %+v", got, want)
			}
			if got := ref.identifier(); got != c.id {
				t.Errorf("identifier: got %s, want %s", got, c.id)
			}
		})
	}

	for _, bad := range []string{"", "Nginx", "nginx:", "nginx:a b", "../etc", "nginx@sha256:short", "https://docker.io/nginx"} {
		if ref, err := ParseReference(bad); err == nil {
			t.Errorf("%q should be rejected, got %s", bad, ref)
		}
	}
}
