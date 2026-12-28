package bundle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBundleManager(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "gocker-bundle-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	layout := NewLayout(tempDir)
	bm := NewBundleManager(layout)

	id := "c8a19d3f10be"

	if bm.Exists(id) {
		t.Fatalf("bundle should not exist before creation")
	}

	b, err := bm.Create(context.Background(), id, nil)
	if err != nil {
		t.Fatalf("failed to create bundle: %v", err)
	}

	if b.ID != id {
		t.Errorf("expected ID %s, got %s", id, b.ID)
	}
	if !bm.Exists(id) {
		t.Errorf("expected bundle to exist after creation")
	}

	rootFSStat, err := os.Stat(b.RootFS)
	if err != nil || !rootFSStat.IsDir() {
		t.Errorf("expected rootfs directory to be created: %v", err)
	}

	gotBundle, err := bm.Get(id)
	if err != nil {
		t.Fatalf("failed to get existing bundle: %v", err)
	}
	if gotBundle.Path != b.Path {
		t.Errorf("bundle path mismatch: got %s, expected %s", gotBundle.Path, b.Path)
	}

	list, err := bm.List()
	if err != nil || len(list) != 1 || list[0] != id {
		t.Errorf("expected list to contain %s, got %v", id, list)
	}

	if err := bm.Delete(id); err != nil {
		t.Fatalf("failed to delete bundle: %v", err)
	}
	if bm.Exists(id) {
		t.Errorf("bundle should not exist after deletion")
	}
}

func TestBundleManager_RejectsInvalidAndTraversalIDs(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "gocker-bundle-sec-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	layout := NewLayout(tempDir)
	bm := NewBundleManager(layout)

	validID := "a1b2c3d4e5f6"
	if _, err := bm.Create(context.Background(), validID, nil); err != nil {
		t.Fatalf("failed to create valid bundle: %v", err)
	}

	maliciousIDs := []string{
		"",
		".",
		"..",
		"../",
		"../containers",
		"../../",
		"testcontainer01",
		"A1B2C3D4E5F6",
	}

	for _, badID := range maliciousIDs {
		if bm.Exists(badID) {
			t.Errorf("Exists(%q) should return false", badID)
		}
		if _, err := bm.Create(context.Background(), badID, nil); err == nil {
			t.Errorf("Create(%q) should fail, got nil", badID)
		}
		if _, err := bm.Get(badID); err == nil {
			t.Errorf("Get(%q) should fail, got nil", badID)
		}
		if err := bm.Delete(badID); err == nil {
			t.Errorf("Delete(%q) should fail, got nil", badID)
		}
	}

	// Ensure the valid bundle and containers directory are untouched
	if !bm.Exists(validID) {
		t.Fatalf("valid bundle %q was unexpectedly removed", validID)
	}
}

// failingSource : 파일을 하나 쓴 뒤 실패하는 RootFSSource
type failingSource struct{ err error }

func (s failingSource) Unpack(_ context.Context, dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "partial"), []byte("x"), 0644); err != nil {
		return err
	}
	return s.err
}

// RootFS를 푸는 데 실패하면 만들다 만 bundle 디렉터리가 남지 않아야 한다
func TestBundleManager_CreateRemovesBundleOnUnpackFailure(t *testing.T) {
	bm := NewBundleManager(NewLayout(t.TempDir()))
	id, want := "c8a19d3f10be", errors.New("broken layer")

	if _, err := bm.Create(context.Background(), id, failingSource{want}); !errors.Is(err, want) {
		t.Fatalf("got %v, want the unpack error", err)
	}
	if bm.Exists(id) {
		t.Error("bundle directory should be removed after a failed unpack")
	}
}

// panickingSource : 파일을 하나 쓴 뒤 패닉이 나는 RootFSSource
type panickingSource struct{}

func (panickingSource) Unpack(ctx context.Context, dir string) error {
	_ = failingSource{}.Unpack(ctx, dir)
	panic("broken layer")
}

// RootFS를 풀다가 패닉이 나도 마찬가지다. 남으면 호출자가 복구해도 같은 ID로 다시 만들 수 없다.
func TestBundleManager_CreateRemovesBundleOnUnpackPanic(t *testing.T) {
	bm := NewBundleManager(NewLayout(t.TempDir()))
	const id = "c8a19d3f10be"

	func() {
		defer func() {
			if got := recover(); got != "broken layer" {
				t.Fatalf("recovered %v, want the unpack panic", got)
			}
		}()
		_, _ = bm.Create(context.Background(), id, panickingSource{})
	}()
	if bm.Exists(id) {
		t.Error("bundle directory should be removed after a panic")
	}
	if _, err := bm.Create(context.Background(), id, nil); err != nil {
		t.Errorf("create after the panic: %v", err)
	}
}
