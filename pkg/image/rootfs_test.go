package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// tarLayer : 이름과 내용의 쌍으로 압축하지 않은 레이어를 만든다
func tarLayer(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for i := 0; i < len(files); i += 2 {
		if err := w.WriteHeader(&tar.Header{Name: files[i], Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(files[i+1]))}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := w.Write([]byte(files[i+1])); err != nil {
			t.Fatalf("tar body: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	return buf.Bytes()
}

func TestImage_UnpackAppliesLayersInOrder(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"),
		tarLayer(t, "version", "1", "old", "x"),
		tarLayer(t, "version", "2", ".wh.old", ""),
	)
	img := e.pull(t, "app", "linux/amd64").Image

	dir := t.TempDir()
	if err := img.Unpack(context.Background(), dir); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "version")); err != nil || string(got) != "2" {
		t.Errorf("version: %q (err=%v), want the upper layer's 2", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old")); !os.IsNotExist(err) {
		t.Errorf("file deleted by the upper layer should be gone (err=%v)", err)
	}
}

func TestImage_UnpackDetectsDamagedStore(t *testing.T) {
	e := newPullEnv(t)
	layer := tarLayer(t, "a", "original")
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), layer)
	img := e.pull(t, "app", "linux/amd64").Image

	// 크기는 그대로 두고 내용만 바꾼다. tar로는 여전히 멀쩡해서 diff ID를 대조해야만 알 수 있다.
	path, _ := e.store.blobPath(img.Layers[0].Digest)
	if err := os.WriteFile(path, bytes.Replace(layer, []byte("original"), []byte("tampered"), 1), 0644); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if err := img.Unpack(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "diff ID") {
		t.Fatalf("got %v, want a diff ID mismatch", err)
	}
}

// 이미지를 찾은 뒤 푸는 사이에 다른 프로세스가 지운 경우
func TestImage_UnpackAfterRemoval(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), tarLayer(t, "a", "1"))
	img := e.pull(t, "app", "linux/amd64").Image
	if _, err := e.m.Remove(img.Name); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := img.Unpack(context.Background(), t.TempDir()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// 푸는 동안에는 rmi가 레이어를 지우지 못한다
func TestImage_UnpackHoldsLayers(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), tarLayer(t, "a", "1"), tarLayer(t, "b", "2"))
	img := e.pull(t, "app", "linux/amd64").Image

	release, err := e.store.Retain() // Unpack이 잡는 것과 같은 잠금
	if err != nil {
		t.Fatal(err)
	}
	if res, err := e.m.Remove(img.Name); err != nil || res.Freed != 0 {
		t.Fatalf("remove while unpacking: %+v err=%v", res, err)
	}
	if err := img.Unpack(context.Background(), t.TempDir()); err != nil {
		t.Errorf("layers in use must still be there: %v", err)
	}
	release()
}

func TestImage_UnpackCanceled(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), tarLayer(t, "a", "1"))
	img := e.pull(t, "app", "linux/amd64").Image
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := img.Unpack(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestImage_RunsOnHost(t *testing.T) {
	img := Image{Config: ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "s390x"}}}
	if img.RunsOnHost() {
		t.Error("s390x image should not run on this host")
	}
}

func TestManager_Get(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "v1", testImage("linux", "amd64"), []byte("layer"))
	img := e.pull(t, "app:v1", "linux/amd64").Image

	for _, target := range []string{e.name("app:v1"), img.ID.Encoded()[:12], img.ID.String()} {
		if got, err := e.m.Get(target); err != nil || got.Name != img.Name {
			t.Errorf("get %s: %q (err=%v)", target, got.Name, err)
		}
	}
	for _, target := range []string{e.name("app"), "nginx", digest.FromString("x").Encoded()[:12]} {
		if _, err := e.m.Get(target); !errors.Is(err, ErrNotFound) {
			t.Errorf("get %s: got %v, want ErrNotFound", target, err)
		}
	}
	if _, err := e.m.Get("Invalid Name"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("an invalid name is not the same as a missing image: %v", err)
	}
}
