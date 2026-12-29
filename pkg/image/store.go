package image

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/oyt2020/gocker/pkg/util"
)

const (
	ingestDirName       = "ingest"       // 내려받는 중인 파일
	contentLockFileName = "content.lock" // blob의 삭제와 사용이 겹치지 않게 한다
	indexLockFileName   = "index.lock"   // index.json의 "읽기 → 고치기 → 쓰기"를 묶는다

	// maxMetadataSize 메모리에 읽는 blob(매니페스트, 이미지 설정)의 최대 크기
	maxMetadataSize = 8 << 20
)

// Store 로컬 이미지 저장소. 표준 형식인 OCI Image Layout을 따른다.
//
//	oci-layout              형식 버전
//	index.json              이미지 이름 → 매니페스트 digest
//	blobs/sha256/<digest>   매니페스트, 이미지 설정, 레이어
//
// blob은 내용의 해시가 곧 이름이라 한번 저장되면 바뀌지 않고, 여러 이미지가 같은 레이어를 공유한다.
// 이미지의 "존재"는 index.json의 항목으로 정의된다. 항목에서 닿을 수 없는 blob은 Prune이 지운다.
type Store struct {
	dir string
}

// NewStore : dir 아래에 이미지를 저장하는 Store 생성 (디렉터리는 처음 쓸 때 만든다)
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

func (s *Store) blobPath(dgst digest.Digest) (string, error) {
	// digest는 레지스트리가 보낸 값이다. 형식을 검증해야 경로로 써도 blobs/ 밖으로 나가지 않는다.
	if err := dgst.Validate(); err != nil {
		return "", fmt.Errorf("invalid digest %q: %w", dgst, err)
	}
	return filepath.Join(s.dir, ocispec.ImageBlobsDir, dgst.Algorithm().String(), dgst.Encoded()), nil
}

// HasBlob : desc의 blob이 이미 저장되어 있는지 확인한다. 크기가 다르면 없는 것으로 본다.
func (s *Store) HasBlob(desc ocispec.Descriptor) (bool, error) {
	path, err := s.blobPath(desc.Digest)
	if err != nil {
		return false, err
	}
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat blob: %w", err)
	}
	return fi.Mode().IsRegular() && fi.Size() == desc.Size, nil
}

// WriteBlob : r의 내용을 desc의 blob으로 저장한다.
// 크기와 digest가 desc와 일치할 때만 저장소에 나타나며, 그 전에 실패하면 아무것도 남지 않는다.
func (s *Store) WriteBlob(desc ocispec.Descriptor, r io.Reader) (err error) {
	path, err := s.blobPath(desc.Digest)
	if err != nil {
		return err
	}
	ingest := filepath.Join(s.dir, ingestDirName)
	for _, dir := range []string{ingest, filepath.Dir(path)} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create image store dir: %w", err)
		}
	}

	tmp, err := os.CreateTemp(ingest, "blob-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()

	verifier := desc.Digest.Verifier()
	// 선언된 크기보다 1바이트만 더 읽어, 끝없이 보내는 서버가 디스크를 채우지 못하게 한다
	n, err := io.Copy(io.MultiWriter(tmp, verifier), io.LimitReader(r, desc.Size+1))
	if err != nil {
		return fmt.Errorf("write blob %s: %w", desc.Digest, err)
	}
	if n != desc.Size {
		return fmt.Errorf("blob %s: size mismatch (expected %d bytes)", desc.Digest, desc.Size)
	}
	if !verifier.Verified() {
		return fmt.Errorf("blob %s: digest mismatch", desc.Digest)
	}

	if err := tmp.Chmod(0644); err != nil {
		return fmt.Errorf("chmod blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync blob: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("store blob: %w", err)
	}
	return nil
}

// OpenBlob : 레이어처럼 큰 blob을 읽기 위해 연다. 닫을 책임은 호출자에게 있다.
func (s *Store) OpenBlob(desc ocispec.Descriptor) (*os.File, error) {
	path, err := s.blobPath(desc.Digest)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open blob: %w", err)
	}
	return f, nil
}

// DiscardDamaged : 저장된 blob이 digest와 다르면 지우고 true를 반환한다. 그래야 다음 Pull이 "이미 있음"으로 넘기지 않고 다시 받는다.
// 이미 쓸 수 없는 파일이므로 다른 프로세스가 읽는 중이어도 지워도 된다.
func (s *Store) DiscardDamaged(desc ocispec.Descriptor) (discarded bool, err error) {
	f, err := s.OpenBlob(desc)
	if err != nil {
		return false, err
	}
	defer f.Close()
	verifier := desc.Digest.Verifier()
	if _, err := io.Copy(verifier, f); err != nil {
		return false, fmt.Errorf("read blob %s: %w", desc.Digest, err)
	}
	if verifier.Verified() {
		return false, nil
	}
	if err := os.Remove(f.Name()); err != nil {
		return false, fmt.Errorf("remove damaged blob: %w", err)
	}
	return true, nil
}

// ReadBlob : 매니페스트나 이미지 설정처럼 작은 blob을 읽고 digest를 검증한다
func (s *Store) ReadBlob(desc ocispec.Descriptor) ([]byte, error) {
	f, err := s.OpenBlob(desc)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataSize+1))
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", desc.Digest, err)
	}
	if len(data) > maxMetadataSize {
		return nil, fmt.Errorf("blob %s is too large to be image metadata", desc.Digest)
	}
	if desc.Digest.Algorithm().FromBytes(data) != desc.Digest {
		return nil, fmt.Errorf("blob %s is corrupted, pull the image again", desc.Digest)
	}
	return data, nil
}

// Entries : 저장된 이미지의 이름과 매니페스트 descriptor를 이름순으로 반환한다
func (s *Store) Entries() ([]ocispec.Descriptor, error) {
	data, err := os.ReadFile(filepath.Join(s.dir, ocispec.ImageIndexFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read image index: %w", err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("unmarshal image index: %w", err)
	}
	return index.Manifests, nil
}

// entryName : index.json 항목에 기록된 이미지 이름
func entryName(desc ocispec.Descriptor) string {
	return desc.Annotations[ocispec.AnnotationRefName]
}

// Tag : name이 desc의 매니페스트를 가리키게 한다. 이미 있던 이름이면 바꾸고, 이전에 가리키던 digest를 반환한다.
// blob을 모두 저장한 뒤 마지막에 호출해야 한다. 그래야 목록에 보이는 이미지는 항상 온전하다.
func (s *Store) Tag(name string, desc ocispec.Descriptor) (previous digest.Digest, err error) {
	desc.Annotations = map[string]string{ocispec.AnnotationRefName: name}
	err = s.updateIndex(func(entries []ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if i := slices.IndexFunc(entries, func(d ocispec.Descriptor) bool { return entryName(d) == name }); i >= 0 {
			previous = entries[i].Digest
			entries[i] = desc
			return entries, nil
		}
		return append(entries, desc), nil
	})
	return previous, err
}

// Untag : name이 manifest를 가리키고 있을 때만 목록에서 뺀다. blob은 지우지 않는다 (Prune 참고).
// 다른 매니페스트를 가리키면 호출자가 찾은 뒤에 다른 pull이 바꾼 것이므로, 그대로 두고 ErrChanged를 반환한다. 없는 이름이면 아무 일도 하지 않는다.
func (s *Store) Untag(name string, manifest digest.Digest) error {
	return s.updateIndex(func(entries []ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		i := slices.IndexFunc(entries, func(d ocispec.Descriptor) bool { return entryName(d) == name })
		if i < 0 {
			return entries, nil
		}
		if entries[i].Digest != manifest {
			return nil, fmt.Errorf("%s: %w", name, ErrChanged)
		}
		return slices.Delete(entries, i, i+1), nil
	})
}

// updateIndex : index.lock을 쥔 채 목록을 읽고 고쳐 쓴다. update가 에러를 반환하면 아무것도 쓰지 않는다.
func (s *Store) updateIndex(update func([]ocispec.Descriptor) ([]ocispec.Descriptor, error)) error {
	unlock, err := s.flock(indexLockFileName, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer unlock()

	entries, err := s.Entries()
	if err != nil {
		return err
	}
	if entries, err = update(entries); err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b ocispec.Descriptor) int { return strings.Compare(entryName(a), entryName(b)) })

	if err := s.writeJSON(ocispec.ImageLayoutFile, ocispec.ImageLayout{Version: ocispec.ImageLayoutVersion}); err != nil {
		return err
	}
	return s.writeJSON(ocispec.ImageIndexFile, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: append([]ocispec.Descriptor{}, entries...), // 비어 있어도 null이 아니라 []로 저장한다
	})
}

func (s *Store) writeJSON(name string, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("marshal %s: %w", name, err)
	}
	return util.WriteFileAtomic(filepath.Join(s.dir, name), buf.Bytes(), 0644)
}

// Retain : 해제할 때까지 다른 gocker 프로세스가 blob을 지우지 못하게 한다.
// 내려받는 중인 blob은 아직 index.json에 없어서, 이 잠금이 없으면 Prune이 쓰이지 않는 것으로 보고 지울 수 있다.
// 여러 프로세스가 함께 잡을 수 있으므로 동시에 여러 이미지를 받는 것은 막지 않는다.
func (s *Store) Retain() (release func(), err error) {
	return s.flock(contentLockFileName, syscall.LOCK_SH)
}

// Prune : 어떤 이미지도 쓰지 않는 blob과, 중단된 다운로드가 남긴 임시 파일을 지우고 확보한 바이트 수를 반환한다.
// 다른 프로세스가 저장소를 쓰는 중이면(Retain) 기다리지 않고 아무것도 지우지 않는다. 남은 것은 다음 Prune이 지운다.
func (s *Store) Prune() (freed int64, err error) {
	unlock, err := s.flock(contentLockFileName, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer unlock()

	// 하나라도 읽지 못하면 그 이미지가 쓰는 레이어를 알 수 없으므로, 지우지 않고 멈춘다
	used := make(map[string]bool)
	entries, err := s.Entries()
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		manifest, err := s.readManifest(entry)
		if err != nil {
			return 0, fmt.Errorf("find layers used by %s: %w", entryName(entry), err)
		}
		for _, desc := range append(manifest.Layers, entry, manifest.Config) {
			path, err := s.blobPath(desc.Digest)
			if err != nil {
				return 0, err
			}
			used[path] = true
		}
	}

	blobs, err := filepath.Glob(filepath.Join(s.dir, ocispec.ImageBlobsDir, "*", "*"))
	if err != nil {
		return 0, err
	}
	partial, err := filepath.Glob(filepath.Join(s.dir, ingestDirName, "*"))
	if err != nil {
		return 0, err
	}
	for _, path := range append(blobs, partial...) {
		if used[path] {
			continue
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return freed, fmt.Errorf("prune: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return freed, fmt.Errorf("prune: %w", err)
		}
		freed += fi.Size()
	}
	return freed, nil
}

func (s *Store) readManifest(desc ocispec.Descriptor) (ocispec.Manifest, error) {
	var manifest ocispec.Manifest
	data, err := s.ReadBlob(desc)
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("unmarshal manifest %s: %w", desc.Digest, err)
	}
	return manifest, nil
}

func (s *Store) flock(name string, how int) (unlock func(), err error) {
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return nil, fmt.Errorf("create image store dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock image store: %w", err)
	}
	return func() { _ = f.Close() }, nil // close가 flock도 해제한다
}
