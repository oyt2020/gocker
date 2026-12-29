package util

import (
	"fmt"
	"os"
	"syscall"
)

// groupAndOthers 소유자가 아닌 사용자의 권한 비트
const groupAndOthers = 0o077

// OpenPrivateAppend : 소유자만 읽고 쓸 수 있는 파일을 이어 쓰기로 연다. 없으면 만든다.
//
// os.OpenFile의 권한은 새로 만드는 파일에만 적용되므로, 이미 있던 파일이면 연 뒤에 다른 사용자의 권한을 없앤다.
// 다른 사용자가 소유한 파일은 열지 않는다 (CheckOwner).
// 일반 파일이 아니면(예: /dev/null로 이어지는 링크) 내용이 남지 않으므로 권한을 건드리지 않는다.
func OpenPrivateAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if err := makePrivate(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("make %s private: %w", path, err)
	}
	return f, nil
}

func makePrivate(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := CheckOwner(info); err != nil {
		return err
	}
	if info.Mode().Perm()&groupAndOthers == 0 {
		return nil
	}
	return f.Chmod(info.Mode().Perm() &^ groupAndOthers)
}

// CheckOwner : 이 프로세스의 사용자가 소유한 파일이나 폴더인지 확인한다.
// 다른 사용자가 소유했으면 권한을 줄여도 그 사용자가 계속 접근하고 권한을 되돌릴 수 있다.
func CheckOwner(info os.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("owned by uid %d, not by uid %d", stat.Uid, os.Geteuid())
	}
	return nil
}
