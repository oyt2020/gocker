package registry

import (
	"reflect"
	"testing"
)

func TestBearerChallenge(t *testing.T) {
	cases := []struct {
		name    string
		headers []string
		want    map[string]string
		ok      bool
	}{
		{
			"docker hub",
			[]string{`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/nginx:pull"`},
			map[string]string{"realm": "https://auth.docker.io/token", "service": "registry.docker.io", "scope": "repository:library/nginx:pull"},
			true,
		},
		{
			"comma inside quotes and spaces between parameters",
			[]string{`bearer realm="https://a/t", scope="repository:x:pull,push", Service="s"`},
			map[string]string{"realm": "https://a/t", "scope": "repository:x:pull,push", "service": "s"},
			true,
		},
		{
			"unquoted value",
			[]string{`Bearer realm=https://a/t,service=s`},
			map[string]string{"realm": "https://a/t", "service": "s"},
			true,
		},
		{
			"bearer after basic",
			[]string{`Basic realm="x"`, `Bearer realm="https://a/t"`},
			map[string]string{"realm": "https://a/t"},
			true,
		},
		{"basic only", []string{`Basic realm="x"`}, nil, false},
		{"none", nil, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := bearerChallenge(c.headers)
			if ok != c.ok || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %v (ok=%v), want %v (ok=%v)", got, ok, c.want, c.ok)
			}
		})
	}
}

func TestRepositoryHost(t *testing.T) {
	for domain, want := range map[string]string{"docker.io": "registry-1.docker.io", "ghcr.io": "ghcr.io", "localhost:5000": "localhost:5000"} {
		if got := (Repository{Domain: domain, Name: "a"}).host(); got != want {
			t.Errorf("%s: got %s, want %s", domain, got, want)
		}
	}
}
