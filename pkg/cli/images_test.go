package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/image"
	"github.com/oyt2020/gocker/pkg/registry"
)

type mockImages struct {
	images    []image.Image
	pulled    []string
	platform  string
	pullErr   error
	removed   []string
	removeErr error
}

func (m *mockImages) Pull(_ context.Context, name string, opts image.PullOptions) (image.PullResult, error) {
	if m.pullErr != nil {
		return image.PullResult{}, m.pullErr
	}
	m.pulled = append(m.pulled, name)
	m.platform = opts.Platform
	layer := ocispec.Descriptor{Digest: digest.FromString("layer"), Size: 2048}
	opts.OnLayer(layer, image.LayerDownloading)
	opts.OnLayer(layer, image.LayerDone)
	return image.PullResult{Image: mockImage(name, "linux", "amd64"), Updated: true}, nil
}

func (m *mockImages) List() ([]image.Image, error) { return m.images, nil }

func (m *mockImages) Get(target string) (image.Image, error) {
	for _, img := range m.images {
		if img.Name == target {
			return img, nil
		}
	}
	return image.Image{}, fmt.Errorf("%s: %w", target, image.ErrNotFound)
}

func (m *mockImages) Remove(target string) (image.RemoveResult, error) {
	if m.removeErr != nil {
		return image.RemoveResult{}, m.removeErr
	}
	m.removed = append(m.removed, target)
	return image.RemoveResult{Name: target, Freed: 1024}, nil
}

func mockImage(name, os, arch string) image.Image {
	return image.Image{
		Name:     name,
		ID:       digest.FromString(name),
		Manifest: ocispec.Descriptor{Digest: digest.FromString("manifest of " + name)},
		Config:   ocispec.Image{Platform: ocispec.Platform{OS: os, Architecture: arch}},
		Size:     3 << 20,
	}
}

// captureStdout : fn이 표준 출력에 쓴 내용을 반환한다
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	return string(out)
}

func TestDispatcher_Pull(t *testing.T) {
	m := &mockImages{}
	d := NewDispatcher(&mockRuntime{}, m, nil)

	out := captureStdout(t, func() {
		if err := d.Execute(context.Background(), []string{"pull", "--platform=linux/arm64", "nginx"}); err != nil {
			t.Errorf("pull: %v", err)
		}
	})
	if !slices.Equal(m.pulled, []string{"nginx"}) || m.platform != "linux/arm64" {
		t.Errorf("pulled %v for platform %q", m.pulled, m.platform)
	}
	for _, want := range []string{"다운로드 중 (2.0 KiB)", ": 완료", "Digest: sha256:", "다운로드 완료"} {
		if !strings.Contains(out, want) {
			t.Errorf("output should contain %q:\n%s", want, out)
		}
	}

	for _, args := range [][]string{{"pull"}, {"pull", "a", "b"}} {
		if err := d.Execute(context.Background(), args); err == nil {
			t.Errorf("%v should fail", args)
		}
	}
}

func TestDispatcher_PullExplainsDeniedAccess(t *testing.T) {
	m := &mockImages{pullErr: fmt.Errorf("pull x: %w", registry.ErrDenied)}
	err := NewDispatcher(&mockRuntime{}, m, nil).Execute(context.Background(), []string{"pull", "x"})
	if err == nil || !strings.Contains(err.Error(), "비공개") {
		t.Fatalf("got %v, want a hint about private images", err)
	}
}

func TestDispatcher_ImagesFilters(t *testing.T) {
	m := &mockImages{images: []image.Image{
		mockImage("docker.io/library/busybox:latest", "linux", "arm64"),
		mockImage("docker.io/library/nginx:latest", "linux", "amd64"),
	}}
	d := NewDispatcher(&mockRuntime{}, m, nil)

	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"images"}, []string{"busybox", "nginx"}},
		{[]string{"images", "--name", "NGINX"}, []string{"nginx"}},
		{[]string{"images", "--platform", "linux/arm64"}, []string{"busybox"}},
		{[]string{"images", "--name", "nothing"}, nil},
	}
	for _, c := range cases {
		out := captureStdout(t, func() {
			if err := d.Execute(context.Background(), c.args); err != nil {
				t.Errorf("%v: %v", c.args, err)
			}
		})
		if !strings.HasPrefix(out, "REPOSITORY") {
			t.Errorf("%v: header is missing:\n%s", c.args, out)
		}
		for _, name := range []string{"busybox", "nginx"} {
			if got, want := strings.Contains(out, name), slices.Contains(c.want, name); got != want {
				t.Errorf("%v: %s listed=%v, want %v", c.args, name, got, want)
			}
		}
	}

	if err := d.Execute(context.Background(), []string{"images", "--platform", "a/b/c/d/e"}); err == nil {
		t.Error("invalid platform should fail")
	}
}

func TestDispatcher_Rmi(t *testing.T) {
	m := &mockImages{}
	d := NewDispatcher(&mockRuntime{}, m, nil)
	out := captureStdout(t, func() {
		if err := d.Execute(context.Background(), []string{"rmi", "nginx", "redis"}); err != nil {
			t.Errorf("rmi: %v", err)
		}
	})
	if !slices.Equal(m.removed, []string{"nginx", "redis"}) || !strings.Contains(out, "1.0 KiB 확보") {
		t.Errorf("removed %v, output:\n%s", m.removed, out)
	}
	m.removeErr = fmt.Errorf("nginx: %w", image.ErrChanged)
	if err := d.Execute(context.Background(), []string{"rmi", "nginx"}); err == nil || !strings.Contains(err.Error(), "다른 pull") {
		t.Errorf("rmi of an updated image: %v, want an explanation", err)
	}
	m.removeErr = nil
	if err := d.Execute(context.Background(), []string{"rmi"}); err == nil {
		t.Error("rmi without arguments should fail")
	}
}
