package util

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/pkg/archive/compression"
	"github.com/opencontainers/go-digest"
)

// tarEntry : 테스트 레이어에 넣을 tar 항목
type tarEntry struct {
	hdr  tar.Header
	body string
}

func tarDir(name string, mode int64) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: mode}}
}

func tarFile(name string, mode int64, body string) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode}, body: body}
}

func tarSymlink(name, target string) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0777}}
}

// tarHardlink : 원본과 inode를 공유하므로 권한도 원본과 같은 값을 적어야 한다 (실제 레이어도 그렇다)
func tarHardlink(name, target string, mode int64) tarEntry {
	return tarEntry{hdr: tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target, Mode: mode}}
}

// buildLayer : 항목들을 순서대로 담은 레이어를 만든다
func buildLayer(t *testing.T, comp compression.Compression, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	cw, err := compression.CompressStream(&buf, comp)
	if err != nil {
		t.Fatalf("compress stream: %v", err)
	}
	tw := tar.NewWriter(cw)
	for _, e := range entries {
		e.hdr.Size = int64(len(e.body))
		if err := tw.WriteHeader(&e.hdr); err != nil {
			t.Fatalf("write header %s: %v", e.hdr.Name, err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatalf("write body %s: %v", e.hdr.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := cw.Close(); err != nil {
		t.Fatalf("close compressor: %v", err)
	}
	return buf.Bytes()
}

// applyLayers : 레이어들을 아래층부터 차례로 새 rootfs에 적용하고 그 경로를 반환한다
func applyLayers(t *testing.T, layers ...[]byte) string {
	t.Helper()
	root := t.TempDir()
	for i, l := range layers {
		if err := ApplyLayer(context.Background(), bytes.NewReader(l), root, ""); err != nil {
			t.Fatalf("apply layer %d: %v", i, err)
		}
	}
	return root
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Errorf("read %s: %v", path, err)
		return
	}
	if string(got) != want {
		t.Errorf("%s: got %q, want %q", path, got, want)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s should not exist (err=%v)", path, err)
	}
}

func TestApplyLayer_PreservesLinksAndModes(t *testing.T) {
	root := applyLayers(t, buildLayer(t, compression.Gzip,
		tarDir("tmp/", 01777),
		tarDir("bin/", 0755),
		tarFile("bin/su", 04755, "su"),
		tarFile("bin/perl", 0755, "perl"),
		tarHardlink("bin/perl5", "bin/perl", 0755),
		tarSymlink("bin/sh", "/bin/busybox"),
	))

	modes := map[string]os.FileMode{
		"tmp":      os.ModeDir | os.ModeSticky | 0777,
		"bin/su":   os.ModeSetuid | 0755,
		"bin/perl": 0755,
	}
	for name, want := range modes {
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			t.Errorf("lstat %s: %v", name, err)
			continue
		}
		if fi.Mode() != want {
			t.Errorf("%s: got mode %v, want %v", name, fi.Mode(), want)
		}
	}

	orig, err := os.Stat(filepath.Join(root, "bin/perl"))
	if err != nil {
		t.Fatalf("stat bin/perl: %v", err)
	}
	linked, err := os.Stat(filepath.Join(root, "bin/perl5"))
	if err != nil {
		t.Fatalf("hard link was not created: %v", err)
	}
	if !os.SameFile(orig, linked) {
		t.Errorf("bin/perl5 should be a hard link to bin/perl")
	}

	if target, err := os.Readlink(filepath.Join(root, "bin/sh")); err != nil || target != "/bin/busybox" {
		t.Errorf("symlink target: got %q (err=%v), want /bin/busybox", target, err)
	}
}

func TestApplyLayer_Whiteout(t *testing.T) {
	root := applyLayers(t,
		buildLayer(t, compression.Gzip,
			tarDir("etc/", 0755),
			tarFile("etc/old.conf", 0644, "old"),
			tarFile("etc/keep.conf", 0644, "keep"),
			tarDir("data/", 0755),
			tarFile("data/a", 0644, "a"),
			tarFile("data/b", 0644, "b"),
		),
		buildLayer(t, compression.Gzip,
			tarFile("etc/.wh.old.conf", 0644, ""),  // 파일 하나 삭제
			tarFile("data/.wh..wh..opq", 0644, ""), // 아래층의 data/ 내용을 모두 가림
			tarFile("data/c", 0644, "c"),
		),
	)

	assertAbsent(t, filepath.Join(root, "etc/old.conf"))
	assertAbsent(t, filepath.Join(root, "etc/.wh.old.conf"))
	assertContent(t, filepath.Join(root, "etc/keep.conf"), "keep")

	entries, err := os.ReadDir(filepath.Join(root, "data"))
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "c" {
		t.Errorf("opaque directory should only contain c, got %v", entries)
	}
}

func TestApplyLayer_UpperLayerReplacesLower(t *testing.T) {
	root := applyLayers(t,
		buildLayer(t, compression.Gzip,
			tarFile("version", 0644, "a longer first version"),
			tarFile("was-file", 0644, "x"),
			tarSymlink("was-link", "version"),
		),
		buildLayer(t, compression.Gzip,
			tarFile("version", 0600, "v2"),
			tarDir("was-file/", 0755),
			tarFile("was-link", 0644, "regular"),
		),
	)

	assertContent(t, filepath.Join(root, "version"), "v2")
	if fi, err := os.Stat(filepath.Join(root, "version")); err != nil || fi.Mode() != 0600 {
		t.Errorf("version: mode should be 0600 (info=%v, err=%v)", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "was-file")); err != nil || !fi.IsDir() {
		t.Errorf("was-file should have become a directory (err=%v)", err)
	}
	// 링크를 따라가 version을 덮어쓰지 않고, 링크 자체가 일반 파일로 바뀌어야 한다
	if fi, err := os.Lstat(filepath.Join(root, "was-link")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("was-link should have become a regular file (err=%v)", err)
	}
}

// 레이어가 어떤 경로를 담고 있어도 rootfs 밖의 파일을 만들거나 바꾸거나 연결할 수 없어야 한다
func TestApplyLayer_StaysInsideRoot(t *testing.T) {
	cases := []struct {
		name    string
		entries func(outside string) []tarEntry
	}{
		{"absolute symlink", func(outside string) []tarEntry {
			return []tarEntry{tarSymlink("evil", outside), tarFile("evil/secret", 0644, "pwned")}
		}},
		{"relative symlink", func(string) []tarEntry {
			return []tarEntry{tarSymlink("evil", "../outside"), tarFile("evil/secret", 0644, "pwned")}
		}},
		{"dot-dot path", func(string) []tarEntry {
			return []tarEntry{tarFile("../outside/secret", 0644, "pwned")}
		}},
		{"hard link to outside", func(string) []tarEntry {
			return []tarEntry{tarHardlink("stolen", "../outside/secret", 0644)}
		}},
		{"hard link through symlink", func(outside string) []tarEntry {
			return []tarEntry{tarSymlink("evil", outside), tarHardlink("stolen", "evil/secret", 0644)}
		}},
		{"whiteout through symlink", func(outside string) []tarEntry {
			return []tarEntry{tarSymlink("evil", outside), tarFile("evil/.wh.secret", 0644, "")}
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			root, outside := filepath.Join(base, "rootfs"), filepath.Join(base, "outside")
			for _, d := range []string{root, outside} {
				if err := os.Mkdir(d, 0755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			}
			secret := filepath.Join(outside, "secret")
			if err := os.WriteFile(secret, []byte("original"), 0644); err != nil {
				t.Fatalf("write secret: %v", err)
			}

			// 거부하든 rootfs 안으로 가두든 상관없다. 밖이 그대로인지만 확인한다.
			err := ApplyLayer(context.Background(), bytes.NewReader(buildLayer(t, compression.Gzip, c.entries(outside)...)), root, "")
			t.Logf("apply result: %v", err)

			assertContent(t, secret, "original")
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
				t.Errorf("outside directory changed: %v (err=%v)", entries, err)
			}
			if fi, err := os.Stat(secret); err != nil || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
				t.Errorf("outside file must not be hard linked into the rootfs (err=%v)", err)
			}
		})
	}
}

func TestApplyLayer_Ownership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing file owners requires root")
	}
	data := tarDir("data/", 0700)
	data.hdr.Uid, data.hdr.Gid = 999, 998
	link := tarSymlink("link", "data")
	link.hdr.Uid, link.hdr.Gid = 1000, 1000

	root := applyLayers(t, buildLayer(t, compression.Gzip, data, link))

	for name, want := range map[string][2]uint32{"data": {999, 998}, "link": {1000, 1000}} {
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("lstat %s: %v", name, err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != want[0] || st.Gid != want[1] {
			t.Errorf("%s: got owner %d:%d, want %d:%d", name, st.Uid, st.Gid, want[0], want[1])
		}
	}
}

// 압축 방식은 확장자가 아니라 내용으로 판별한다
func TestExtractArchive_DetectsCompressionByContent(t *testing.T) {
	cases := []struct {
		fileName string
		comp     compression.Compression
	}{
		{"plain.tar", compression.Uncompressed},
		{"gzip.tar.gz", compression.Gzip},
		{"gzip-without-extension", compression.Gzip},
		{"zstd.tar.zst", compression.Zstd},
	}
	for _, c := range cases {
		t.Run(c.fileName, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), c.fileName)
			if err := os.WriteFile(path, buildLayer(t, c.comp, tarFile("hello", 0644, "hi")), 0644); err != nil {
				t.Fatalf("write archive: %v", err)
			}
			root := t.TempDir()
			if err := ExtractArchive(context.Background(), path, root); err != nil {
				t.Fatalf("extract: %v", err)
			}
			assertContent(t, filepath.Join(root, "hello"), "hi")
		})
	}
}

// 파일을 모두 푼 뒤에야 드러나는 손상(끝에 있는 gzip 체크섬)도 에러가 되어야 한다
func TestApplyLayer_CorruptedChecksum(t *testing.T) {
	layer := buildLayer(t, compression.Gzip, tarFile("hello", 0644, "hi"))
	layer[len(layer)-8] ^= 0xff // gzip 트레일러: CRC32(4바이트) + 크기(4바이트)

	if err := ApplyLayer(context.Background(), bytes.NewReader(layer), t.TempDir(), ""); err == nil {
		t.Fatal("expected an error for a corrupted gzip checksum")
	}
}

func TestApplyLayer_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := ApplyLayer(ctx, bytes.NewReader(buildLayer(t, compression.Gzip, tarFile("hello", 0644, "hi"))), t.TempDir(), "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// diff ID는 압축을 푼 내용의 digest이므로 압축 방식이 달라도 같아야 한다
func TestApplyLayer_VerifiesDiffID(t *testing.T) {
	entry := tarFile("hello", 0644, "hi")
	diffID := digest.FromBytes(buildLayer(t, compression.Uncompressed, entry))

	for _, comp := range []compression.Compression{compression.Uncompressed, compression.Gzip, compression.Zstd} {
		if err := ApplyLayer(context.Background(), bytes.NewReader(buildLayer(t, comp, entry)), t.TempDir(), diffID); err != nil {
			t.Errorf("compression %v: %v", comp, err)
		}
	}
	for _, wrong := range []digest.Digest{digest.FromString("other"), "sha256:short", "latest"} {
		if err := ApplyLayer(context.Background(), bytes.NewReader(buildLayer(t, compression.Gzip, entry)), t.TempDir(), wrong); err == nil {
			t.Errorf("diff ID %q should be rejected", wrong)
		}
	}
}
