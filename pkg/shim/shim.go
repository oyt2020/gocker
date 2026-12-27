// Package shim 백그라운드 컨테이너 하나를 끝까지 맡는 프로세스(shim)를 띄우고, 아직 살아 있는지 확인한다.
//
// `gocker create`와 `gocker run -d`는 컨테이너보다 먼저 끝난다. 그런데 종료 코드는 부모 프로세스만 받을 수 있고,
// 가상 터미널은 쥐고 있던 프로세스가 끝나면 끊긴다. 그래서 컨테이너가 끝날 때까지 남아 있을 프로세스가 따로 필요하다.
// gocker는 자기 실행 파일을 `gocker shim <id>`로 한 번 더 실행해 그 일을 맡긴다. shim은 컨테이너마다 하나씩 뜨고,
// 컨테이너가 끝나면 함께 끝난다.
//
// 이 패키지는 프로세스를 띄우고 결과를 주고받는 방법만 안다. shim이 컨테이너에 대해 하는 일은 runtime 패키지의 Shim에 있다.
package shim

import (
	"context"
	"errors"
)

// Command shim을 실행하는 gocker의 숨은 명령 이름 (도움말에 나오지 않는다)
const Command = "shim"

// ErrNotLaunched gocker가 띄운 것이 아니라 사용자가 `gocker shim`을 직접 실행했다
var ErrNotLaunched = errors.New("gocker shim is started by gocker itself and cannot be run directly")

// Launcher : 컨테이너를 맡을 shim 프로세스를 띄운다
type Launcher interface {
	// Launch : shim을 띄우고 컨테이너가 만들어질 때까지 기다린다. nil을 반환하면 컨테이너가 만들어졌고 shim이 그 부모다.
	//
	// 실패하거나 ctx가 취소되면 에러를 반환한다. 이때 만들다 만 runc 컨테이너가 남아 있을 수 있으며, 치우는 것은 호출자의 책임이다.
	// 반환한 시점에는 어느 경우든 shim이 실행한 `runc create`가 끝나 있으므로, 곧바로 치워도 뒤늦게 다시 생기지 않는다.
	//
	// shim의 표준 출력과 표준 에러는 logPath에 쌓인다. gocker가 끝난 뒤에 생긴 문제는 여기에만 남는다.
	Launch(ctx context.Context, id, logPath string) error
}
