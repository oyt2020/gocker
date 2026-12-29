package util

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOpenPrivateAppend(t *testing.T) {
	for _, umask := range []int{0o000, 0o022} {
		for name, existing := range map[string]os.FileMode{"new": 0, "0666": 0o666, "0640": 0o640, "0600": 0o600} {
			func() {
				defer syscall.Umask(syscall.Umask(umask))
				path := filepath.Join(t.TempDir(), "app.log")
				want := "added"
				if existing != 0 {
					if err := os.WriteFile(path, []byte("before,"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, existing); err != nil {
						t.Fatal(err)
					}
					want = "before,added"
				}

				f, err := OpenPrivateAppend(path)
				if err != nil {
					t.Fatalf("umask %#o, %s: %v", umask, name, err)
				}
				defer f.Close()
				if _, err := f.WriteString("added"); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if mode := info.Mode().Perm(); mode != 0o600 {
					t.Errorf("umask %#o, %s: mode=%#o, want 0600", umask, name, mode)
				}
				if data, _ := os.ReadFile(path); string(data) != want {
					t.Errorf("umask %#o, %s: content = %q, want %q", umask, name, data, want)
				}
			}()
		}
	}
}

// 장치로 이어지는 링크면 열되, 모두가 쓰는 장치의 권한을 바꾸지 않는다
func TestOpenPrivateAppend_LeavesDeviceAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.Symlink(os.DevNull, path); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // root로 실행했을 때 이 테스트가 실패해도 장치의 권한이 바뀐 채 남지 않게 한다
		if after, err := os.Stat(os.DevNull); err == nil && after.Mode() != before.Mode() {
			_ = os.Chmod(os.DevNull, before.Mode().Perm())
		}
	})
	f, err := OpenPrivateAppend(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if after, err := os.Stat(os.DevNull); err != nil || after.Mode() != before.Mode() {
		t.Fatalf("%s mode = %v, %v; want %v", os.DevNull, after.Mode(), err, before.Mode())
	}
}

func TestOpenPrivateAppend_RejectsForeignOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to change the owner")
	}
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenPrivateAppend(path); err == nil {
		_ = f.Close()
		t.Fatal("a file owned by another user must be rejected")
	}
}
