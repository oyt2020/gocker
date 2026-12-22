package image

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolveArgs(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "rootfs-archive")
	if err := os.WriteFile(existing, []byte("x"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	cases := []struct {
		name       string
		override   string
		args       []string
		wantRootfs string
		wantCmd    []string
	}{
		{"no args", "", nil, DefaultRootFS, nil},
		{"alpine only", "", []string{"alpine"}, DefaultRootFS, nil},
		{"alpine:latest with cmd", "", []string{"alpine:latest", "echo", "hi"}, DefaultRootFS, []string{"echo", "hi"}},
		{"tar.gz path", "", []string{"my.tar.gz", "sh"}, "my.tar.gz", []string{"sh"}},
		{"tgz path", "", []string{"img.tgz"}, "img.tgz", nil},
		{"existing file", "", []string{existing, "ls"}, existing, []string{"ls"}},
		{"command only", "", []string{"echo", "hello"}, DefaultRootFS, []string{"echo", "hello"}},
		{"override takes all args as command", "custom.tar", []string{"alpine", "sh"}, "custom.tar", []string{"alpine", "sh"}},
		{"override without cmd", "custom.tar", nil, "custom.tar", nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rootfs, cmd := ResolveArgs(c.override, c.args)
			if rootfs != c.wantRootfs {
				t.Fatalf("rootfs: got %q, want %q", rootfs, c.wantRootfs)
			}
			if !slices.Equal(cmd, c.wantCmd) {
				t.Fatalf("command: got %v, want %v", cmd, c.wantCmd)
			}
		})
	}
}
