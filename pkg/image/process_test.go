package image

import (
	"errors"
	"slices"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func ptr(s string) *string { return &s }

func TestResolveProcess_Args(t *testing.T) {
	nginx := ocispec.ImageConfig{Entrypoint: []string{"/docker-entrypoint.sh"}, Cmd: []string{"nginx", "-g", "daemon off;"}}
	python := ocispec.ImageConfig{Cmd: []string{"python3"}}

	cases := []struct {
		name   string
		config ocispec.ImageConfig
		o      Overrides
		want   []string
	}{
		{"entrypoint and cmd", nginx, Overrides{}, []string{"/docker-entrypoint.sh", "nginx", "-g", "daemon off;"}},
		{"command replaces cmd only", nginx, Overrides{Command: []string{"nginx", "-v"}}, []string{"/docker-entrypoint.sh", "nginx", "-v"}},
		{"entrypoint drops image cmd", nginx, Overrides{Entrypoint: ptr("/bin/sh")}, []string{"/bin/sh"}},
		{"entrypoint with command", nginx, Overrides{Entrypoint: ptr("/bin/sh"), Command: []string{"-c", "id"}}, []string{"/bin/sh", "-c", "id"}},
		{"empty entrypoint with command", nginx, Overrides{Entrypoint: ptr(""), Command: []string{"id"}}, []string{"id"}},
		{"cmd only", python, Overrides{}, []string{"python3"}},
		{"command without entrypoint", python, Overrides{Command: []string{"bash"}}, []string{"bash"}},
		{"archive default", ArchiveConfig(), Overrides{}, []string{"/bin/sh"}},
		{"archive command", ArchiveConfig(), Overrides{Command: []string{"ls"}}, []string{"ls"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := slices.Clone(c.config.Cmd)
			p, err := ResolveProcess(c.config, c.o)
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if !slices.Equal(p.Args, c.want) {
				t.Errorf("args: got %q, want %q", p.Args, c.want)
			}
			if !slices.Equal(c.config.Cmd, before) {
				t.Errorf("image config was modified: %q", c.config.Cmd)
			}
		})
	}

	for name, c := range map[string]struct {
		config ocispec.ImageConfig
		o      Overrides
	}{
		"image without command":            {ocispec.ImageConfig{}, Overrides{}},
		"entrypoint removed, cmd not used": {nginx, Overrides{Entrypoint: ptr("")}},
	} {
		if _, err := ResolveProcess(c.config, c.o); !errors.Is(err, ErrNoCommand) {
			t.Errorf("%s: got %v, want ErrNoCommand", name, err)
		}
	}
}

func TestResolveProcess_Env(t *testing.T) {
	base := []string{"PATH=/usr/bin", "VERSION=1", "EMPTY=", "no-equal-sign", "=no-name", "VERSION=2"}
	cases := []struct {
		name string
		o    []string
		want []string
	}{
		{"image only", nil, []string{"PATH=/usr/bin", "VERSION=2", "EMPTY="}},
		{"add and replace in place", []string{"NEW=x", "PATH=/bin", "NEW=y"}, []string{"PATH=/bin", "VERSION=2", "EMPTY=", "NEW=y"}},
		{"value containing equal signs", []string{"OPTS=a=b=c"}, []string{"PATH=/usr/bin", "VERSION=2", "EMPTY=", "OPTS=a=b=c"}},
		{"name only removes", []string{"VERSION", "UNKNOWN"}, []string{"PATH=/usr/bin", "EMPTY="}},
		{"prefix of another name is a different variable", []string{"VER=0"}, []string{"PATH=/usr/bin", "VERSION=2", "EMPTY=", "VER=0"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := ResolveProcess(ocispec.ImageConfig{Cmd: []string{"x"}, Env: base}, Overrides{Env: c.o})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if !slices.Equal(p.Env, c.want) {
				t.Errorf("got %q, want %q", p.Env, c.want)
			}
		})
	}
	for _, bad := range []string{"", "=value"} {
		if _, err := ResolveProcess(ArchiveConfig(), Overrides{Env: []string{bad}}); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestResolveProcess_WorkingDir(t *testing.T) {
	cases := []struct{ image, override, want string }{
		{"", "", ""},
		{"/data", "", "/data"},
		{"app", "", "/app"},
		{"../../etc", "", "/etc"},
		{"/data", "/srv/../tmp/", "/tmp"},
	}
	for _, c := range cases {
		p, err := ResolveProcess(ocispec.ImageConfig{Cmd: []string{"x"}, WorkingDir: c.image}, Overrides{WorkingDir: c.override})
		if err != nil || p.WorkingDir != c.want {
			t.Errorf("image %q, override %q: got %q (err=%v), want %q", c.image, c.override, p.WorkingDir, err, c.want)
		}
	}
	if _, err := ResolveProcess(ArchiveConfig(), Overrides{WorkingDir: "relative"}); err == nil {
		t.Error("a relative working directory from the user should be rejected")
	}
}

func TestResolveProcess_StopSignal(t *testing.T) {
	cases := []struct{ in, want, ignored string }{
		{"", "", ""},
		{"SIGQUIT", "SIGQUIT", ""}, // nginx
		{"SIGINT", "SIGINT", ""},   // postgres
		{"winch", "SIGWINCH", ""},
		{"3", "SIGQUIT", ""},
		{"SIGRTMIN+3", "37", ""}, // systemd 이미지
		{"SIGNOPE", "", "SIGNOPE"},
		{"0", "", "0"},
	}
	for _, c := range cases {
		p, err := ResolveProcess(ocispec.ImageConfig{Cmd: []string{"x"}, StopSignal: c.in}, Overrides{})
		if err != nil || p.StopSignal != c.want || p.IgnoredStopSignal != c.ignored {
			t.Errorf("%q: got %q, ignored %q (err=%v), want %q, ignored %q", c.in, p.StopSignal, p.IgnoredStopSignal, err, c.want, c.ignored)
		}
	}
}

func TestResolveProcess_ReportsIgnoredUser(t *testing.T) {
	for user, ignored := range map[string]bool{
		"": false, "0": false, "root": false, "0:0": false, "root:root": false,
		"472": true, "nobody": true, "1000:0": true, "0:1000": true,
	} {
		p, err := ResolveProcess(ocispec.ImageConfig{Cmd: []string{"x"}, User: user}, Overrides{})
		if err != nil {
			t.Fatalf("%q: %v", user, err)
		}
		want := ""
		if ignored {
			want = user
		}
		if p.IgnoredUser != want {
			t.Errorf("user %q: ignored=%q, want %q", user, p.IgnoredUser, want)
		}
	}
}
