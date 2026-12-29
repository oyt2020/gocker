package image

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func blobDesc(content string) ocispec.Descriptor {
	return ocispec.Descriptor{Digest: digest.FromString(content), Size: int64(len(content))}
}

// storedFiles : 저장소에 있는 blob과 임시 파일의 수
func storedFiles(t *testing.T, s *Store) (blobs, partial int) {
	t.Helper()
	b, _ := filepath.Glob(filepath.Join(s.dir, "blobs", "*", "*"))
	p, _ := filepath.Glob(filepath.Join(s.dir, ingestDirName, "*"))
	return len(b), len(p)
}

func TestStore_WriteAndReadBlob(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "images"))
	desc := blobDesc("hello")

	if has, err := s.HasBlob(desc); err != nil || has {
		t.Fatalf("empty store: has=%v err=%v", has, err)
	}
	if err := s.WriteBlob(desc, strings.NewReader("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if has, err := s.HasBlob(desc); err != nil || !has {
		t.Fatalf("after write: has=%v err=%v", has, err)
	}
	if data, err := s.ReadBlob(desc); err != nil || string(data) != "hello" {
		t.Fatalf("read: %q err=%v", data, err)
	}
	if _, partial := storedFiles(t, s); partial != 0 {
		t.Errorf("%d temporary files left", partial)
	}
}

func TestStore_WriteBlobRejectsBadContent(t *testing.T) {
	negative := blobDesc("hello")
	negative.Size = -1
	cases := map[string]struct {
		desc ocispec.Descriptor
		r    io.Reader
	}{
		"different content":  {blobDesc("hello"), strings.NewReader("hallo")},
		"too short":          {blobDesc("hello"), strings.NewReader("hell")},
		"too long":           {blobDesc("hello"), strings.NewReader("hello and more")},
		"connection dropped": {blobDesc("hello"), io.MultiReader(strings.NewReader("he"), iotest.ErrReader(io.ErrUnexpectedEOF))},
		"negative size":      {negative, strings.NewReader("hello")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := NewStore(t.TempDir())
			if err := s.WriteBlob(c.desc, c.r); err == nil {
				t.Fatal("expected an error")
			}
			if blobs, partial := storedFiles(t, s); blobs != 0 || partial != 0 {
				t.Errorf("nothing should remain, got %d blobs and %d temporary files", blobs, partial)
			}
		})
	}
}

// digest는 레지스트리가 보낸 값이므로, 경로로 쓰였을 때 저장소 밖을 가리킬 수 없어야 한다
func TestStore_RejectsInvalidDigest(t *testing.T) {
	base := t.TempDir()
	s := NewStore(filepath.Join(base, "images"))
	for _, d := range []digest.Digest{"", "latest", "sha256:../../../escape", "../../escape:abc", "sha256:ABC"} {
		desc := ocispec.Descriptor{Digest: d, Size: 1}
		if err := s.WriteBlob(desc, strings.NewReader("x")); err == nil {
			t.Errorf("write %q should fail", d)
		}
		if _, err := s.OpenBlob(desc); err == nil {
			t.Errorf("open %q should fail", d)
		}
		if _, err := s.HasBlob(desc); err == nil {
			t.Errorf("has %q should fail", d)
		}
	}
	if entries, _ := os.ReadDir(base); len(entries) > 1 {
		t.Errorf("files were created outside the store: %v", entries)
	}
}

func TestStore_ReadBlobDetectsCorruption(t *testing.T) {
	s := NewStore(t.TempDir())
	desc := blobDesc("hello")
	if err := s.WriteBlob(desc, strings.NewReader("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	path, _ := s.blobPath(desc.Digest)
	if err := os.WriteFile(path, []byte("jello"), 0644); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := s.ReadBlob(desc); err == nil {
		t.Fatal("corrupted blob should not be returned")
	}
}

func TestStore_TagReplacesAndUntagRemoves(t *testing.T) {
	s := NewStore(t.TempDir())
	first, second := blobDesc("first"), blobDesc("second")

	if prev, err := s.Tag("b", first); err != nil || prev != "" {
		t.Fatalf("first tag: prev=%q err=%v", prev, err)
	}
	if _, err := s.Tag("a", first); err != nil {
		t.Fatalf("tag a: %v", err)
	}
	if prev, err := s.Tag("b", second); err != nil || prev != first.Digest {
		t.Fatalf("replacing should return the previous digest: prev=%q err=%v", prev, err)
	}

	entries, err := s.Entries()
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries: %v err=%v", entries, err)
	}
	if entryName(entries[0]) != "a" || entryName(entries[1]) != "b" || entries[1].Digest != second.Digest {
		t.Errorf("unexpected entries: %+v", entries)
	}

	if err := s.Untag("b", first.Digest); !errors.Is(err, ErrChanged) { // 이전에 가리키던 것
		t.Fatalf("untag with the previous digest: %v, want ErrChanged", err)
	}
	if entries, _ := s.Entries(); len(entries) != 2 {
		t.Fatalf("a refused untag must not change the index: %+v", entries)
	}
	for range 2 { // 없는 이름을 지우는 것도 성공해야 한다
		if err := s.Untag("b", second.Digest); err != nil {
			t.Fatalf("untag: %v", err)
		}
	}
	if entries, _ := s.Entries(); len(entries) != 1 || entryName(entries[0]) != "a" {
		t.Errorf("after untag: %+v", entries)
	}

	layout, err := os.ReadFile(filepath.Join(s.dir, "oci-layout"))
	if err != nil || !strings.Contains(string(layout), `"imageLayoutVersion": "1.0.0"`) {
		t.Errorf("oci-layout: %q err=%v", layout, err)
	}
}

// 다른 프로세스가 이미지를 받는 중이면, 아직 이름이 붙지 않은 blob을 지우면 안 된다
func TestStore_PruneSkipsWhileRetained(t *testing.T) {
	s := NewStore(t.TempDir())
	release, err := s.Retain()
	if err != nil {
		t.Fatalf("retain: %v", err)
	}
	other, err := s.Retain() // 여러 pull이 동시에 잡을 수 있다
	if err != nil {
		t.Fatalf("second retain: %v", err)
	}
	if err := s.WriteBlob(blobDesc("downloading"), strings.NewReader("downloading")); err != nil {
		t.Fatalf("write: %v", err)
	}

	release()
	if freed, err := s.Prune(); err != nil || freed != 0 {
		t.Fatalf("prune while retained: freed=%d err=%v", freed, err)
	}
	if blobs, _ := storedFiles(t, s); blobs != 1 {
		t.Fatalf("blob in use was removed")
	}

	other()
	if freed, err := s.Prune(); err != nil || freed != int64(len("downloading")) {
		t.Fatalf("prune after release: freed=%d err=%v", freed, err)
	}
}

// 매니페스트를 읽지 못하면 어떤 레이어가 쓰이는지 알 수 없다. 이때 지우면 멀쩡한 이미지까지 망가진다.
func TestStore_PruneStopsOnUnreadableManifest(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.WriteBlob(blobDesc("layer"), strings.NewReader("layer")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := s.Tag("broken", blobDesc("missing manifest")); err != nil {
		t.Fatalf("tag: %v", err)
	}
	if _, err := s.Prune(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v, want a missing manifest error", err)
	}
	if blobs, _ := storedFiles(t, s); blobs != 1 {
		t.Error("blobs must be kept when a manifest cannot be read")
	}
}

func TestStore_PruneRemovesInterruptedDownloads(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := os.MkdirAll(filepath.Join(s.dir, ingestDirName), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, ingestDirName, "blob-1"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	if freed, err := s.Prune(); err != nil || freed != 5 {
		t.Fatalf("freed=%d err=%v", freed, err)
	}
}
