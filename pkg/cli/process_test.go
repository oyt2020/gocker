package cli

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/runtime"
)

func TestDispatcher_ProcessFlags(t *testing.T) {
	t.Setenv("GOCKER_TEST_HOST_VAR", "from-host")
	_ = os.Unsetenv("GOCKER_TEST_UNSET")
	flags := []string{"-e", "A=1", "-e", "A=2", "-e", "B=x,y=z", "-e", "GOCKER_TEST_HOST_VAR", "-e", "GOCKER_TEST_UNSET", "-w", "/srv", "--entrypoint", "/bin/echo", "alpine", "hi"}

	rt := &mockRuntime{}
	d := NewDispatcher(rt, localImages(), nil)
	for _, cmd := range []string{"create", "run"} {
		if err := d.Execute(context.Background(), append([]string{cmd}, flags...)); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}

	for cmd, opts := range map[string]runtime.CreateOptions{"create": rt.createdOpts[0], "run": rt.runOpts[0].CreateOptions} {
		if want := []string{"/bin/echo", "hi"}; !slices.Equal(opts.Command, want) {
			t.Errorf("%s: command %q, want %q", cmd, opts.Command, want)
		}
		if want := []string{"A=2", "B=x,y=z", "GOCKER_TEST_HOST_VAR=from-host"}; !slices.Equal(opts.Env, want) {
			t.Errorf("%s: env %q, want %q", cmd, opts.Env, want)
		}
		if opts.WorkingDir != "/srv" || opts.StopSignal != "" {
			t.Errorf("%s: workdir %q, stop signal %q", cmd, opts.WorkingDir, opts.StopSignal)
		}
	}
}

func TestDispatcher_DefaultCommand(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"create", "alpine"}, []string{"/bin/sh"}},
		{[]string{"create", "--entrypoint", "/bin/date", "alpine"}, []string{"/bin/date"}},
		{[]string{"create", "--entrypoint", "", "alpine", "ls"}, []string{"ls"}},
	}
	for _, c := range cases {
		rt := &mockRuntime{}
		if err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), c.args); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		if got := rt.createdOpts[0].Command; !slices.Equal(got, c.want) {
			t.Errorf("%v: command %q, want %q", c.args, got, c.want)
		}
	}
}

func TestDispatcher_RejectsInvalidProcessFlags(t *testing.T) {
	for _, args := range [][]string{
		{"run", "-e", "=x", "alpine"},
		{"run", "-e", "", "alpine"},
		{"run", "-w", "relative", "alpine"},
		{"create", "--entrypoint", "", "alpine"}, // 실행할 명령이 남지 않는다
	} {
		rt := &mockRuntime{}
		if err := NewDispatcher(rt, localImages(), nil).Execute(context.Background(), args); err == nil {
			t.Errorf("%v should fail", args)
		}
		if len(rt.createdOpts)+len(rt.runOpts) != 0 {
			t.Errorf("%v: nothing should be created", args)
		}
	}
}

func TestProcessFlags_WarnsAboutIgnoredSettings(t *testing.T) {
	resolve := func(config ocispec.ImageConfig) string {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("pipe: %v", err)
		}
		old := os.Stderr
		os.Stderr = w
		defer func() { os.Stderr = old }()
		if _, err := (&processFlags{}).resolve(config, []string{"x"}); err != nil {
			t.Errorf("resolve: %v", err)
		}
		_ = w.Close()
		out, _ := io.ReadAll(r)
		return string(out)
	}

	if out := resolve(ocispec.ImageConfig{User: "472", StopSignal: "SIGNOPE"}); !strings.Contains(out, `"472"`) || !strings.Contains(out, `"SIGNOPE"`) {
		t.Errorf("both settings should be mentioned: %q", out)
	}
	if out := resolve(ocispec.ImageConfig{User: "root", StopSignal: "SIGQUIT"}); out != "" {
		t.Errorf("nothing to warn about, got %q", out)
	}
}
