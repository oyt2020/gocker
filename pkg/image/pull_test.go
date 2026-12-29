package image

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/registry"
	"github.com/oyt2020/gocker/pkg/registry/registrytest"
)

type pullEnv struct {
	srv   *registrytest.Server
	store *Store
	m     Manager
}

func newPullEnv(t *testing.T) *pullEnv {
	t.Helper()
	srv := registrytest.New(t)
	store := NewStore(t.TempDir())
	return &pullEnv{srv: srv, store: store, m: NewManager(store, registry.NewClient(srv.Transport()))}
}

// name : 가짜 레지스트리에 있는 이미지의 이름
func (e *pullEnv) name(repoTag string) string { return e.srv.Domain() + "/" + repoTag }

func (e *pullEnv) pull(t *testing.T, repoTag, platform string) PullResult {
	t.Helper()
	res, err := e.m.Pull(context.Background(), e.name(repoTag), PullOptions{Platform: platform})
	if err != nil {
		t.Fatalf("pull %s: %v", repoTag, err)
	}
	return res
}

func (e *pullEnv) names(t *testing.T) []string {
	t.Helper()
	images, err := e.m.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	names := []string{}
	for _, img := range images {
		names = append(names, strings.TrimPrefix(img.Name, e.srv.Domain()+"/"))
	}
	return names
}

func testImage(os, arch string) ocispec.Image {
	return ocispec.Image{
		Platform: ocispec.Platform{OS: os, Architecture: arch},
		Config:   ocispec.ImageConfig{Cmd: []string{"run-" + arch}},
	}
}

func TestPull_SelectsPlatformFromIndex(t *testing.T) {
	e := newPullEnv(t)
	amd, _ := e.srv.AddImage(t, "app", "", testImage("linux", "amd64"), []byte("base"), []byte("amd"))
	arm, _ := e.srv.AddImage(t, "app", "", testImage("linux", "arm64"), []byte("arm"))
	attestation := e.srv.AddManifest(t, "app", "", ocispec.MediaTypeImageManifest, map[string]int{"schemaVersion": 2})
	attestation.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	e.srv.AddIndex(t, "app", "latest", attestation, arm, amd)

	res := e.pull(t, "app", "linux/amd64")
	if !res.Updated || res.Image.Manifest.Digest != amd.Digest || res.Image.Name != e.name("app:latest") {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := res.Image.Config.Config.Cmd; len(got) != 1 || got[0] != "run-amd64" {
		t.Errorf("image config was not read: %v", got)
	}
	if len(res.Image.Layers) != 2 || res.Image.Layers[0].Digest != digest.FromString("base") {
		t.Errorf("layers should be listed from the bottom: %+v", res.Image.Layers)
	}
	for _, l := range res.Image.Layers {
		if has, err := e.store.HasBlob(l); err != nil || !has {
			t.Errorf("layer %s is not stored (err=%v)", l.Digest, err)
		}
	}

	// 같은 이름으로 다른 플랫폼을 받으면 그 이미지로 바뀌고, 이전 이미지만 쓰던 레이어는 정리된다
	if res := e.pull(t, "app", "linux/arm64"); !res.Updated || res.Image.Manifest.Digest != arm.Digest {
		t.Fatalf("unexpected result for arm64: %+v", res)
	}
	if names := e.names(t); !slices.Equal(names, []string{"app:latest"}) {
		t.Errorf("images: %v", names)
	}
	if has, _ := e.store.HasBlob(ocispec.Descriptor{Digest: digest.FromString("amd"), Size: 3}); has {
		t.Error("layers of the replaced image should be removed")
	}

	_, err := e.m.Pull(context.Background(), e.name("app"), PullOptions{Platform: "linux/s390x"})
	if !errors.Is(err, ErrNoPlatform) || !strings.Contains(err.Error(), "linux/amd64") {
		t.Errorf("got %v, want ErrNoPlatform listing the available platforms", err)
	}
}

func TestPull_DownloadsOnlyWhatIsMissing(t *testing.T) {
	e := newPullEnv(t)
	base := digest.FromString("base")
	// 같은 레이어가 한 이미지에 두 번, 그리고 다른 이미지에도 들어 있다
	e.srv.AddImage(t, "one", "latest", testImage("linux", "amd64"), []byte("base"), []byte("one"), []byte("base"))
	e.srv.AddImage(t, "two", "latest", testImage("linux", "amd64"), []byte("base"), []byte("two"))

	e.pull(t, "one", "linux/amd64")
	e.pull(t, "two", "linux/amd64")
	if res := e.pull(t, "one", "linux/amd64"); res.Updated {
		t.Error("pulling an unchanged image should report it as up to date")
	}
	if n := e.srv.Downloads(base); n != 1 {
		t.Errorf("shared layer was downloaded %d times, want 1", n)
	}
}

func TestPull_ReportsLayerProgress(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), []byte("a"), []byte("b"))

	run := func() map[LayerStatus]int {
		counts := map[LayerStatus]int{}
		_, err := e.m.Pull(context.Background(), e.name("app"), PullOptions{
			Platform: "linux/amd64",
			OnLayer:  func(_ ocispec.Descriptor, s LayerStatus) { counts[s]++ }, // 잠금 없이 써도 안전해야 한다 (-race로 확인)
		})
		if err != nil {
			t.Fatalf("pull: %v", err)
		}
		return counts
	}
	if c := run(); c[LayerDownloading] != 2 || c[LayerDone] != 2 || c[LayerExists] != 0 {
		t.Errorf("first pull: %v", c)
	}
	if c := run(); c[LayerExists] != 2 || c[LayerDownloading] != 0 {
		t.Errorf("second pull: %v", c)
	}
}

// 내용이 digest와 다른 레이어가 하나라도 있으면 이미지가 목록에 나타나면 안 되고,
// 다시 받을 때는 이미 검증된 레이어를 재사용해야 한다
func TestPull_CorruptedLayerThenRetry(t *testing.T) {
	e := newPullEnv(t)
	// 손상된 레이어를 동시에 받는 수만큼의 정상 레이어 뒤에 둔다. 앞의 것이 하나라도 끝나야 받기 시작하므로, 실패했을 때
	// 검증을 마친 레이어가 반드시 있다. 나머지는 받는 도중에 취소되어 저장되지 않았을 수 있다.
	var good [][]byte
	for i := range maxParallelDownloads {
		good = append(good, fmt.Appendf(nil, "good-%d", i))
	}
	bad := digest.FromString("bad!")
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), append(good, []byte("bad!"))...)
	e.srv.ReplaceBlob(bad, []byte("evil"))

	if _, err := e.m.Pull(context.Background(), e.name("app"), PullOptions{Platform: "linux/amd64"}); err == nil {
		t.Fatal("expected a digest mismatch")
	}
	if names := e.names(t); len(names) != 0 {
		t.Fatalf("a failed pull must not create an image: %v", names)
	}
	downloads := make(map[digest.Digest]int) // 검증을 마치고 저장된 레이어 → 지금까지 내려받은 횟수
	for _, layer := range good {
		dgst := digest.FromBytes(layer)
		has, err := e.store.HasBlob(ocispec.Descriptor{Digest: dgst, Size: int64(len(layer))})
		if err != nil {
			t.Fatalf("has blob: %v", err)
		}
		if has {
			downloads[dgst] = e.srv.Downloads(dgst)
		}
	}
	if len(downloads) == 0 {
		t.Fatal("layers verified before the failure must be kept")
	}

	e.srv.ReplaceBlob(bad, []byte("bad!"))
	e.pull(t, "app", "linux/amd64")
	for dgst, before := range downloads {
		if n := e.srv.Downloads(dgst); n != before {
			t.Errorf("verified layer %s was downloaded again (%d times, was %d)", dgst, n, before)
		}
	}
}

func TestPull_RecoversFromCorruptedMetadata(t *testing.T) {
	e := newPullEnv(t)
	desc, manifest := e.srv.AddImage(t, "app", "", testImage("linux", "amd64"), []byte("layer"))
	e.srv.AddIndex(t, "app", "latest", desc)
	e.pull(t, "app", "linux/amd64")

	for _, d := range []ocispec.Descriptor{desc, manifest.Config} {
		path, _ := e.store.blobPath(d.Digest)
		if err := os.WriteFile(path, make([]byte, d.Size), 0644); err != nil {
			t.Fatalf("corrupt: %v", err)
		}
		if _, err := e.m.List(); err == nil {
			t.Fatal("list should report the corruption")
		}
		e.pull(t, "app", "linux/amd64")
		if names := e.names(t); len(names) != 1 {
			t.Fatalf("pulling again should repair the image: %v", names)
		}
	}
}

func TestPull_SinglePlatformManifest(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "arm64"), []byte("layer"))

	if _, err := e.m.Pull(context.Background(), e.name("app"), PullOptions{Platform: "linux/amd64"}); !errors.Is(err, ErrNoPlatform) {
		t.Errorf("got %v, want ErrNoPlatform", err)
	}
	if n := e.srv.Downloads(digest.FromString("layer")); n != 0 {
		t.Error("layers should not be downloaded for the wrong platform")
	}
	if res := e.pull(t, "app", "linux/arm64"); res.Image.Manifest.Platform == nil || res.Image.Manifest.Platform.Architecture != "arm64" {
		t.Errorf("platform should be recorded: %+v", res.Image.Manifest)
	}
}

func TestPull_RejectsUnsupportedFormats(t *testing.T) {
	e := newPullEnv(t)
	config := e.srv.AddBlob(ocispec.MediaTypeImageConfig, []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`))
	layer := e.srv.AddBlob(ocispec.MediaTypeImageLayer, []byte("layer"))
	chart := e.srv.AddBlob("application/vnd.cncf.helm.config.v1+json", []byte(`{}`))
	foreign := layer
	foreign.MediaType = "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip"
	v2 := specs.Versioned{SchemaVersion: 2}

	add := func(tag, mediaType string, content any) { e.srv.AddManifest(t, "bad", tag, mediaType, content) }
	add("schema1", "application/vnd.docker.distribution.manifest.v1+prettyjws", map[string]int{"schemaVersion": 1})
	add("helm", ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: v2, MediaType: ocispec.MediaTypeImageManifest, Config: chart})
	add("foreign-layer", ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: v2, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{foreign}})
	add("ambiguous", ocispec.MediaTypeImageManifest, map[string]any{
		"schemaVersion": 2, "mediaType": ocispec.MediaTypeImageManifest, "config": config,
		"layers": []ocispec.Descriptor{layer}, "manifests": []ocispec.Descriptor{layer},
	})
	inner := e.srv.AddIndex(t, "bad", "")
	inner.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	e.srv.AddIndex(t, "bad", "nested", inner)

	for _, tag := range []string{"schema1", "helm", "foreign-layer", "ambiguous", "nested"} {
		if _, err := e.m.Pull(context.Background(), e.name("bad:"+tag), PullOptions{Platform: "linux/amd64"}); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: got %v, want ErrUnsupported", tag, err)
		}
	}

	add("layer-count", ocispec.MediaTypeImageManifest, ocispec.Manifest{Versioned: v2, MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layer}})
	if _, err := e.m.Pull(context.Background(), e.name("bad:layer-count"), PullOptions{Platform: "linux/amd64"}); err == nil {
		t.Error("a config that does not match the layers should be rejected")
	}
	if names := e.names(t); len(names) != 0 {
		t.Errorf("no image should have been stored: %v", names)
	}
}

// 본문에 미디어 타입이 없는 매니페스트는 HTTP 헤더로 구분한다 (OCI 명세에서 이 필드는 선택이다)
func TestPull_ManifestWithoutMediaTypeField(t *testing.T) {
	e := newPullEnv(t)
	_, m := e.srv.AddImage(t, "app", "", testImage("linux", "amd64"), []byte("layer"))
	m.MediaType = ""
	e.srv.AddManifest(t, "app", "latest", ocispec.MediaTypeImageManifest, m)
	e.pull(t, "app", "linux/amd64")
}

func TestPull_ConcurrentPullsOfSharedLayers(t *testing.T) {
	e := newPullEnv(t)
	repos := []string{"a", "b", "c", "d"}
	for _, r := range repos {
		e.srv.AddImage(t, r, "latest", testImage("linux", "amd64"), []byte("base"), []byte(r))
	}
	var wg sync.WaitGroup
	for _, r := range append(repos, repos...) {
		wg.Go(func() {
			if _, err := e.m.Pull(context.Background(), e.name(r), PullOptions{Platform: "linux/amd64"}); err != nil {
				t.Errorf("pull %s: %v", r, err)
			}
		})
	}
	wg.Wait()
	if names := e.names(t); len(names) != len(repos) {
		t.Errorf("got %v, want one entry for each of %v", names, repos)
	}
}

func TestPull_Canceled(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), []byte("layer"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := e.m.Pull(ctx, e.name("app"), PullOptions{
		Platform: "linux/amd64",
		OnLayer:  func(ocispec.Descriptor, LayerStatus) { cancel() }, // 레이어를 받기 시작한 순간 취소한다
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if names := e.names(t); len(names) != 0 {
		t.Errorf("a canceled pull must not create an image: %v", names)
	}
	if _, partial := storedFiles(t, e.store); partial != 0 {
		t.Errorf("%d temporary files left", partial)
	}
}

func TestRemove(t *testing.T) {
	e := newPullEnv(t)
	e.srv.AddImage(t, "one", "latest", testImage("linux", "amd64"), []byte("base"), []byte("only-one"))
	e.srv.AddImage(t, "two", "v1", testImage("linux", "amd64"), []byte("base"), []byte("two"))
	e.pull(t, "one", "linux/amd64")
	two := e.pull(t, "two:v1", "linux/amd64")

	if _, err := e.m.Remove(e.name("missing")); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	res, err := e.m.Remove(e.name("one"))
	if err != nil || res.Name != e.name("one:latest") || res.Freed < int64(len("only-one")) {
		t.Fatalf("remove by name: %+v err=%v", res, err)
	}
	if has, _ := e.store.HasBlob(ocispec.Descriptor{Digest: digest.FromString("only-one"), Size: 8}); has {
		t.Error("layer used only by the removed image should be gone")
	}
	if has, _ := e.store.HasBlob(ocispec.Descriptor{Digest: digest.FromString("base"), Size: 4}); !has {
		t.Error("shared layer must be kept")
	}

	if _, err := e.m.Remove(two.Image.ID.Encoded()[:12]); err != nil {
		t.Fatalf("remove by ID: %v", err)
	}
	if blobs, _ := storedFiles(t, e.store); blobs != 0 {
		t.Errorf("%d blobs left after removing every image", blobs)
	}
}

// waitForLockWaiter : 다른 고루틴이 path의 잠금을 기다리기 시작할 때까지 기다린다
func waitForLockWaiter(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inode := fmt.Sprintf(":%d ", info.Sys().(*syscall.Stat_t).Ino)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		locks, err := os.ReadFile("/proc/locks")
		if err != nil {
			t.Skipf("needs /proc/locks: %v", err)
		}
		for line := range strings.Lines(string(locks)) {
			if strings.Contains(line, "->") && strings.Contains(line, inode) { // "->"는 기다리는 쪽이다
				return
			}
		}
	}
	t.Fatal("nobody waits for the lock")
}

// rmi가 이미지를 찾은 뒤 지우기 전에 다른 pull이 같은 이름을 새 이미지로 바꾸면, 새 이미지는 지우지 않고 바뀌었다고 알린다
func TestRemove_AfterRepull(t *testing.T) {
	for _, by := range []string{"ID", "name"} {
		t.Run(by, func(t *testing.T) {
			e := newPullEnv(t)
			e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), []byte("old"))
			a := e.pull(t, "app", "linux/amd64").Image
			before, err := e.store.Entries()
			if err != nil {
				t.Fatal(err)
			}

			// B까지 받아 두고 이름만 A로 되돌린다. 받는 동안 A의 레이어가 정리되지 않게 한다.
			release, err := e.store.Retain()
			if err != nil {
				t.Fatal(err)
			}
			e.srv.AddImage(t, "app", "latest", testImage("linux", "amd64"), []byte("new"))
			b := e.pull(t, "app", "linux/amd64").Image
			release()
			if a.Manifest.Digest == b.Manifest.Digest {
				t.Fatal("expected a different manifest")
			}
			setIndex := func(entries []ocispec.Descriptor) {
				t.Helper()
				if err := e.store.writeJSON(ocispec.ImageIndexFile, ocispec.Index{Manifests: entries}); err != nil {
					t.Fatal(err)
				}
			}
			after, err := e.store.Entries()
			if err != nil {
				t.Fatal(err)
			}
			setIndex(before)

			unlock, err := e.store.flock(indexLockFileName, syscall.LOCK_EX)
			if err != nil {
				t.Fatal(err)
			}
			target := map[string]string{"ID": a.ID.Encoded()[:12], "name": a.Name}[by]
			removed := make(chan error, 1)
			go func() {
				_, err := e.m.Remove(target)
				removed <- err
			}()
			waitForLockWaiter(t, filepath.Join(e.store.dir, indexLockFileName)) // A를 찾았고, 이제 이름을 빼려고 한다
			setIndex(after)
			unlock()

			if err := <-removed; !errors.Is(err, ErrChanged) || !strings.Contains(err.Error(), a.Name) {
				t.Errorf("remove error = %v, want ErrChanged for %s", err, a.Name)
			}
			got, err := e.m.Get(b.Name)
			if err != nil || got.Manifest.Digest != b.Manifest.Digest {
				t.Fatalf("new tag lost: %s: %v", b.Name, err)
			}
			for _, desc := range append(b.Layers, b.Manifest, a.Manifest) { // 충돌이면 정리도 하지 않으므로 A의 것도 남아 있다
				if has, err := e.store.HasBlob(desc); err != nil || !has {
					t.Errorf("blob %s was removed: %v", desc.Digest, err)
				}
			}

			// 바뀐 것을 확인하고 다시 지우면 지워진다
			if _, err := e.m.Remove(b.Name); err != nil {
				t.Errorf("remove the new image: %v", err)
			}
			if blobs, _ := storedFiles(t, e.store); blobs != 0 {
				t.Errorf("%d blobs left", blobs)
			}
		})
	}
}

// 한 이미지에 이름이 여러 개면 ID만으로는 어느 이름을 지울지 알 수 없다
func TestRemove_AmbiguousID(t *testing.T) {
	e := newPullEnv(t)
	for _, tag := range []string{"v1", "latest"} {
		e.srv.AddImage(t, "app", tag, testImage("linux", "amd64"), []byte("layer"))
		e.pull(t, "app:"+tag, "linux/amd64")
	}
	images, err := e.m.List()
	if err != nil || len(images) != 2 || images[0].ID != images[1].ID {
		t.Fatalf("list: %+v err=%v", images, err)
	}
	_, err = e.m.Remove(images[0].ID.Encoded()[:12])
	if err == nil || !strings.Contains(err.Error(), "app:v1") {
		t.Fatalf("got %v, want an error listing the names", err)
	}
	if _, err := e.m.Remove(e.name("app:v1")); err != nil {
		t.Fatalf("remove by name: %v", err)
	}
	if names := e.names(t); !slices.Equal(names, []string{"app:latest"}) {
		t.Errorf("the other name must still work: %v", names)
	}
}
