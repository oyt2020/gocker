package util

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractArchiveWithAlpine(t *testing.T) {
	assetsTar := filepath.Join("..", "..", "assets", "alpine-minirootfs.tar.gz")
	if _, err := os.Stat(assetsTar); os.IsNotExist(err) {
		t.Skip("assets/alpine-minirootfs.tar.gz does not exist, skipping")
	}

	rootfs := t.TempDir()
	if err := ExtractArchive(context.Background(), assetsTar, rootfs); err != nil {
		t.Fatalf("failed to extract rootfs: %v", err)
	}

	// Verify essential files in Alpine rootfs
	for _, name := range []string{"bin/busybox", "etc/os-release"} {
		if _, err := os.Stat(filepath.Join(rootfs, name)); err != nil {
			t.Errorf("expected /%s to exist in rootfs: %v", name, err)
		}
	}
}
