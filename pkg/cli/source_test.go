package cli

import (
	"context"
	"io"
	"os"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/oyt2020/gocker/pkg/image"
)

// localImages : 호스트에서 실행할 수 있는 alpine이 로컬에 있는 이미지 저장소
func localImages() *mockImages {
	img := mockImage("alpine", "linux", goruntime.GOARCH)
	img.Config.Config.Cmd = []string{"/bin/sh"}
	return &mockImages{images: []image.Image{img}}
}

// captureStderr : fn이 표준 에러에 쓴 내용을 반환한다
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	return string(out)
}

func TestDispatcher_RunAppliesImageConfig(t *testing.T) {
	images := localImages()
	web := mockImage("web", "linux", goruntime.GOARCH)
	web.Config.Config.Entrypoint = []string{"/entry.sh"}
	web.Config.Config.Cmd = []string{"serve"}
	web.Config.Config.Env = []string{"PORT=80", "MODE=prod"}
	web.Config.Config.WorkingDir = "/srv"
	web.Config.Config.StopSignal = "SIGQUIT"
	images.images = append(images.images, web)

	rt := &mockRuntime{}
	if err := NewDispatcher(rt, images, nil).Execute(context.Background(), []string{"run", "-e", "PORT=8080", "web"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	opts := rt.runOpts[0].CreateOptions
	if opts.Image != "web" || !slices.Equal(opts.Command, []string{"/entry.sh", "serve"}) || !slices.Equal(opts.Env, []string{"PORT=8080", "MODE=prod"}) ||
		opts.WorkingDir != "/srv" || opts.StopSignal != "SIGQUIT" {
		t.Errorf("image config was not applied: %+v", opts)
	}
	if len(images.pulled) != 0 {
		t.Errorf("a local image must not be pulled again: %v", images.pulled)
	}
}

// 없는 이미지는 자동으로 받는다. 진행 상황이 표준 출력에 섞이면 `ID=$(gocker run -d ...)`이 깨진다.
func TestDispatcher_PullsMissingImage(t *testing.T) {
	images := localImages()
	rt := &mockRuntime{}
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			if err := NewDispatcher(rt, images, nil).Execute(context.Background(), []string{"run", "-d", "redis", "redis-server"}); err != nil {
				t.Errorf("run: %v", err)
			}
		})
	})
	if !slices.Equal(images.pulled, []string{"redis"}) || images.platform != "" {
		t.Errorf("pulled %v for platform %q, want redis for the host platform", images.pulled, images.platform)
	}
	if strings.TrimSpace(stdout) != "c0ffee000001" {
		t.Errorf("stdout should only contain the container ID, got %q", stdout)
	}
	if !strings.Contains(stderr, "다운로드 완료") {
		t.Errorf("progress should go to stderr, got %q", stderr)
	}
}

func TestDispatcher_RejectsUnusableSources(t *testing.T) {
	images := localImages()
	other := "arm64"
	if goruntime.GOARCH == other {
		other = "amd64"
	}
	images.images = append(images.images, mockImage("foreign", "linux", other))

	cases := []struct {
		args []string
		want string
	}{
		{[]string{"run"}, "이미지를 지정해야"},
		{[]string{"create"}, "이미지를 지정해야"},
		{[]string{"run", "rootfs.tar.gz", "sh"}, "--rootfs"},
		{[]string{"run", "./rootfs", "sh"}, "--rootfs"},
		{[]string{"run", "foreign"}, "실행할 수 없습니다"},
	}
	for _, c := range cases {
		rt := &mockRuntime{}
		err := NewDispatcher(rt, images, nil).Execute(context.Background(), c.args)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want an error containing %q", c.args, err, c.want)
		}
		if len(rt.runOpts)+len(rt.createdOpts)+len(images.pulled) != 0 {
			t.Errorf("%v: nothing should be created or pulled", c.args)
		}
	}
}

func TestDispatcher_RootfsArchive(t *testing.T) {
	images := &mockImages{}
	rt := &mockRuntime{}
	if err := NewDispatcher(rt, images, nil).Execute(context.Background(), []string{"create", "--rootfs", "my.tar.gz", "alpine", "x"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	opts := rt.createdOpts[0]
	if opts.Image != "my.tar.gz" || opts.RootFS != image.ArchiveRootFS("my.tar.gz") || !slices.Equal(opts.Command, []string{"alpine", "x"}) {
		t.Errorf("with --rootfs every argument is the command: %+v", opts)
	}
	if len(images.pulled) != 0 {
		t.Errorf("no image is needed, pulled %v", images.pulled)
	}
}
