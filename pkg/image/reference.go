package image

import (
	"fmt"

	"github.com/distribution/reference"

	"github.com/oyt2020/gocker/pkg/registry"
)

// Reference 정규화된 이미지 이름 (예: nginx → docker.io/library/nginx:latest)
type Reference struct {
	named reference.Named
}

// ParseReference : 사용자가 입력한 이미지 이름을 Docker와 같은 규칙으로 정규화한다.
//   - 도메인이 없으면 docker.io, 그 아래 경로가 하나뿐이면 library/ 를 붙인다.
//   - 태그와 digest가 모두 없으면 latest를 붙인다. 둘 다 있으면 digest만 쓴다.
func ParseReference(name string) (Reference, error) {
	named, err := reference.ParseDockerRef(name)
	if err != nil {
		return Reference{}, fmt.Errorf("invalid image name %q: %w", name, err)
	}
	return Reference{named: named}, nil
}

// String : 도메인과 태그(또는 digest)까지 포함한 전체 이름
func (r Reference) String() string { return r.named.String() }

// repository : 이미지가 있는 레지스트리의 저장소
func (r Reference) repository() registry.Repository {
	return registry.Repository{Domain: reference.Domain(r.named), Name: reference.Path(r.named)}
}

// identifier : 매니페스트를 요청할 때 쓰는 태그 또는 digest
func (r Reference) identifier() string {
	if d, ok := r.named.(reference.Digested); ok {
		return d.Digest().String()
	}
	return r.named.(reference.Tagged).Tag() // ParseDockerRef는 digest가 없으면 항상 태그를 붙인다
}
