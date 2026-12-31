# Gocker Phase 2 아키텍처

- 기준: 버전 0.4.1 (`main` 브랜치, 2026-12-31)
- 범위: 이미지를 직접 받아 OCI 번들을 만들고, runc CLI로 컨테이너를 제어하고, 백그라운드 컨테이너를 shim에 맡기는 Phase 2 구조
- 관련 문서: [상태 모델과 라이프사이클](lifecycle.md), [설계 결정 기록](decisions.md), [운영 정책](policies.md), [테스트 보고서](phase2-shim-test-report.md)

## 1. 한눈에 보기

Gocker는 **상주 데몬이 없는 CLI**다. 명령 한 번이 프로세스 한 번이고, 명령이 끝나면 gocker 프로세스도 사라진다. 그래서 다음 세 가지가 구조 전체를 결정한다.

- 컨테이너에 대한 모든 사실은 디스크(`/var/lib/gocker`)와 runc가 가지고 있다. gocker는 메모리에 아무것도 유지하지 않는다.
- 서로 다른 gocker 프로세스가 같은 컨테이너를 동시에 건드릴 수 있으므로, 파일 잠금으로 직렬화한다.
- 컨테이너보다 gocker가 먼저 끝나는 경우(`create`, `run -d`)에는 그 뒤의 일을 맡을 프로세스를 컨테이너마다 하나씩 남긴다. 이것이 shim이다. 출력을 로그에 기록하고, `attach`로 붙은 사람과 컨테이너 사이의 입출력을 중계하고, 컨테이너가 끝나면 종료 코드를 남기고 함께 끝난다.

## 2. 구성 요소

```mermaid
flowchart TD
    main["main.go<br/>시그널을 ctx 취소로 변환, 조립"] --> cli["pkg/cli<br/>플래그 파싱, stdio 연결, 종료 코드"]
    cli --> rt["pkg/runtime<br/>라이프사이클 조율 (API 경계)"]
    cli --> img["pkg/image<br/>pull, 이미지 저장소, 이미지 설정, rootfs 해제"]
    img --> reg["pkg/registry<br/>매니페스트, blob, 익명 토큰"]
    cli --> ctd["pkg/containerd<br/>version / exec"]
    rt --> store["pkg/store<br/>레코드, 상태 머신, 잠금"]
    rt --> bundle["pkg/bundle<br/>번들 디렉터리, 경로"]
    rt --> oci["pkg/oci<br/>config.json 생성"]
    rt --> runc["pkg/runc<br/>runc CLI 래퍼, 콘솔 소켓"]
    rt --> reaper["pkg/reaper<br/>subreaper + pidfd"]
    rt --> shim["pkg/shim<br/>shim 프로세스 띄우기, 생존 확인"]
    rt --> logs["pkg/logs<br/>컨테이너 로그의 형식"]
    rt --> attach["pkg/attach<br/>shim과 gocker attach 사이의 소켓"]
    rt --> util["pkg/util<br/>ID 생성과 검증, tar 해제"]
    bundle --> util
    store --> util
    shim --> util
    img --> util
    reg --> regsrv(["공개 레지스트리"])
    runc --> runcbin(["runc 바이너리"])
    shim -. 같은 실행 파일을 다시 실행 .-> main
    attach <-. 유닉스 소켓 .-> othergocker(["다른 gocker 프로세스"])
    ctd --> ctdd(["containerd 데몬"])
```

### 패키지별 책임

| 패키지 | 책임 | 하지 않는 것 |
|---|---|---|
| `main` | SIGINT, SIGTERM, SIGHUP을 ctx 취소로 바꾸고, 런타임과 CLI를 조립한다 | 명령 처리 |
| `pkg/cli` | 플래그 파싱, 표준 입출력을 어디에 연결할지 결정, 사용자의 터미널 다루기(raw 모드 전환과 복구, 크기 알아내기, 빠져나오는 키), 컨테이너 종료 코드를 프로세스 종료 코드로 반환 | 컨테이너 상태 판단 |
| `pkg/runtime` | 생성, 시작, 실행, 중지, 삭제, 조회의 순서와 실패 처리. CLI가 보는 유일한 인터페이스(`ContainerRuntime`) | 사용자의 터미널 제어, 플래그 해석 |
| `pkg/store` | 메타데이터 레코드 저장(원자적 쓰기), 상태 머신 규칙, 컨테이너 잠금과 이름 잠금 | runc 조회 |
| `pkg/bundle` | 번들 디렉터리 생성과 삭제, 모든 파일 경로 계산(`Layout`), rootfs 소스(`RootFSSource`) 호출 | config.json 내용, rootfs의 출처 |
| `pkg/oci` | OCI 런타임 명세(`config.json`) 생성과 저장 | 번들 경로 |
| `pkg/runc` | `runc create/start/kill/state/delete` 실행, 실패 원인 분류, PTY master 수신(콘솔 소켓) | 상태 저장 |
| `pkg/reaper` | child subreaper 지정, 입양한 프로세스를 잡아 신호 보내기와 종료 상태 수거 | 컨테이너 식별 |
| `pkg/shim` | gocker를 shim 프로세스로 다시 실행하고 결과를 받는다. shim 프로세스의 신호 처리를 정한다. shim이 살아 있는지 파일 잠금으로 확인한다 | shim이 컨테이너에 대해 하는 일 (`pkg/runtime`의 `Shim`) |
| `pkg/logs` | 컨테이너 로그 파일의 형식. 출력에 시각과 출처를 붙여 쓰고, 읽어서 원래 출력으로 되돌린다 | 파일의 위치, 언제까지 읽을지 |
| `pkg/attach` | shim과 `gocker attach`가 주고받는 메시지. 붙어 있는 모두에게 출력을 보내고(shim 쪽), 출력을 받고 입력을 보낸다(`attach` 쪽). 출력을 받지 않는 사람을 끊는다 | 소켓의 위치, 붙을 수 있는 컨테이너인지 판단 |
| `pkg/image` | 이미지 이름 정규화, `pull`의 순서와 플랫폼 선택, 이미지 저장소(OCI Image Layout), 삭제와 정리. 이미지 설정과 사용자 입력을 합쳐 실행할 프로세스를 정한다. 이미지나 로컬 아카이브를 rootfs로 푼다 | HTTP 통신, tar 해제 |
| `pkg/registry` | OCI Distribution API 호출, 익명 토큰 발급, 리다이렉트, 실패 원인 분류 | blob 저장과 크기 검증 |
| `pkg/util` | 컨테이너 ID 생성과 형식 검증, rootfs 아카이브와 이미지 레이어 해제, 원자적 파일 쓰기, 소유자만 읽을 수 있는 파일 열기와 소유자 확인 | |
| `pkg/containerd` | Phase 1에서 만든 containerd 클라이언트 | runc 기반 컨테이너 |

### `pkg/runtime` 내부 파일

| 파일 | 내용 |
|---|---|
| [runtime.go](../pkg/runtime/runtime.go) | 인터페이스, `Create`, `start`, `remove`, `get`, `observe`, `List` |
| [run.go](../pkg/runtime/run.go) | `Run`, 종료 대기, 취소 시 종료 절차, 종료 코드 기록 |
| [stop.go](../pkg/runtime/stop.go) | `stop`과 종료 확인 보조 함수 |
| [shim.go](../pkg/runtime/shim.go) | shim 프로세스의 본체(`Shim`), `stop`과 `rm`이 컨테이너를 맡은 프로세스를 기다리는 규칙 |
| [output.go](../pkg/runtime/output.go) | 컨테이너의 출력(가상 터미널이나 파이프)을 끝날 때까지 읽어 옮긴다. 포그라운드 `run`과 shim이 함께 쓴다 |
| [terminal.go](../pkg/runtime/terminal.go) | 사용자의 키 입력과 터미널 크기를 컨테이너의 가상 터미널로 보낸다. 포그라운드 `run`과 `attach`가 함께 쓴다 |
| [logs.go](../pkg/runtime/logs.go) | `Logs`. 로그를 보여 주고, 컨테이너가 끝날 때까지 따라간다 |
| [attach.go](../pkg/runtime/attach.go) | `Attach`. 실행 중인 컨테이너에 붙고, 컨테이너가 끝나거나 사용자가 그만둘 때까지 기다린다 |
| [resolve.go](../pkg/runtime/resolve.go) | 공개 메서드(`Start`, `Stop`, `Delete`, `Get`, `Logs`)와 컨테이너 참조 해석 |
| [rollback.go](../pkg/runtime/rollback.go) | 역순 롤백 추적기 |
| [state.go](../pkg/runtime/state.go) | `store`의 메타데이터와 상태 타입을 별칭으로 노출 |

## 3. 의존 규칙

- **CLI는 컨테이너에 대해 `runtime`만 안다.** `store`의 타입은 `runtime`이 별칭으로 내보내므로 CLI가 `store`를 직접 import하지 않는다. `pkg/shim`은 숨은 명령 `gocker shim`을 처리하는 데만 쓴다.
- **`runtime`은 하위 패키지를 인터페이스로 주입받는다.** `NewContainerRuntime(bundle, oci, runc, store, reaper, shim)`에 `nil`을 넘기면 기본 구현을 쓴다. 단위 테스트는 여기에 가짜 runc와 가짜 reaper를 넣고, shim은 별도 프로세스 대신 같은 프로세스 안에서 실행한다.
- **하위 패키지끼리는 서로를 모른다.** `store`, `bundle`, `oci`, `runc`, `reaper`, `shim`, `logs`, `attach`는 `util` 외에 서로를 import하지 않는다. 이들을 엮는 것은 `runtime`뿐이다.
- **이미지 쪽은 런타임과 독립적이다.** `pkg/image`와 `pkg/registry`는 `runtime`과 그 하위 패키지를 모르고, `runtime`도 이들을 모른다. 둘을 잇는 것은 CLI다. CLI가 이미지를 찾아 `RootFSSource`로 런타임에 넘기고, 런타임은 그것이 이미지인지 아카이브인지 모른다.
- **다른 프로세스와 만나는 곳은 넷뿐이다.** runc 바이너리는 `pkg/runc`, containerd 데몬은 `pkg/containerd`, gocker 자신을 다시 실행하는 것은 `pkg/shim`, shim과 `gocker attach` 사이의 통신은 `pkg/attach`를 통해서만 한다.
- **네트워크 통신은 `pkg/registry`에만 있다.**

## 4. 명령과 백엔드

| 명령 | 백엔드 | 비고 |
|---|---|---|
| `create`, `start`, `run`, `stop`, `ps`, `rm` | runc | Phase 2에서 새로 구현. containerd가 꺼져 있어도 동작한다 |
| `logs` | 로그 파일 | runc도 쓰지 않는다. shim이 남긴 파일을 읽기만 한다 |
| `attach` | shim | 컨테이너를 맡은 shim의 소켓에 접속한다. runc는 실행 중인지 확인할 때만 쓴다 |
| `pull`, `images`, `rmi` | 레지스트리, 이미지 저장소 | containerd가 꺼져 있어도 동작한다. `create`와 `run`도 이 저장소의 이미지를 쓴다 |
| `version` | containerd | containerd의 버전을 조회한다 |
| `exec` | containerd | containerd 컨테이너만 대상. `gocker run`으로 만든 컨테이너에는 쓸 수 없다. 이후 `runc exec`로 확장 예정 |

containerd 클라이언트는 `version`, `exec`를 호출할 때만 연결한다. 나머지 명령은 containerd 유무와 무관하다.

## 5. 디스크 레이아웃

```
/var/lib/gocker/
├── state/                     ← pkg/store 소유
│   ├── <id>.json              컨테이너 레코드 (이것이 있으면 컨테이너가 존재한다)
│   ├── <id>.lock              컨테이너 잠금 파일 (레코드가 없어지면 함께 지운다)
│   └── names.lock             이름 유일성 검사용 잠금 (잡고 있는 동안만 존재)
├── images/                    ← pkg/image 소유 (OCI Image Layout)
│   ├── oci-layout             형식 버전
│   ├── index.json             이미지 이름 → 매니페스트 digest (이것이 있으면 이미지가 존재한다)
│   ├── blobs/sha256/<digest>  매니페스트, 이미지 설정, 레이어 (여러 이미지가 공유한다)
│   ├── ingest/                내려받는 중인 파일
│   ├── content.lock           레이어 사용(공유)과 정리(배타)를 가르는 잠금
│   └── index.lock             index.json 갱신 잠금
└── containers/<id>/           ← pkg/bundle 소유 (OCI 번들)
    ├── config.json            OCI 런타임 명세
    ├── rootfs/                아카이브를 푼 루트 파일 시스템
    ├── container.pid          runc create가 기록한 init 프로세스의 호스트 PID
    ├── container.log          백그라운드 컨테이너의 출력. 줄마다 시각과 출처가 붙는다 (CRI 로그 형식)
    ├── runc.log               runc 자체의 진단 로그
    ├── shim.log               shim의 에러 로그 (문제가 없으면 비어 있다)
    ├── shim.lock              컨테이너를 맡은 프로세스(shim 또는 포그라운드 run)가 할 일을 마칠 때까지 쥐는 잠금
    └── attach.sock            gocker attach가 접속하는 유닉스 소켓 (shim이 살아 있는 동안만 존재)

/run/runc/<id>/                ← runc 소유 (tmpfs, 재부팅하면 비워진다)
$TMPDIR/gocker-console-<pid>.sock   ← -t일 때 runc create 동안만 존재
```

컨테이너 ID는 12자리 소문자 16진수다. 레코드와 번들은 서로 다른 디렉터리에 있고 소유 패키지도 다르다.

## 6. 대표 흐름: 포그라운드 `run`

`gocker run alpine sh -c 'exit 3'`을 실행했을 때의 순서다.

```mermaid
sequenceDiagram
    participant U as 사용자 셸
    participant C as cli
    participant R as runtime
    participant P as reaper
    participant S as store
    participant B as bundle + oci
    participant X as runc

    U->>C: gocker run alpine sh -c 'exit 3'
    C->>R: Run(opts, stdout/stderr = 터미널)
    R->>P: Adopt() (child subreaper 지정)
    R->>S: Lock(id), 레코드 저장 (CREATED)
    R->>B: 번들 생성, rootfs 해제, config.json 저장
    R->>R: shim.lock 잡기
    R->>X: runc create
    Note over X: runc create가 끝나면 init 프로세스는<br/>고아가 되어 gocker에 입양된다
    R->>X: runc start
    R->>S: 레코드 저장 (RUNNING, pid), Unlock(id)
    R->>P: Child(pid), Wait()
    P-->>R: 종료 코드 3
    R->>S: 레코드 저장 (STOPPED, exitCode 3)
    Note over R: --rm이면 컨테이너를 삭제한다.<br/>그다음 shim.lock을 푼다
    R-->>C: RunResult{ExitCode: 3}
    C-->>U: 프로세스 종료 코드 3
```

실행 방식에 따라 달라지는 부분은 다음과 같다.

| 실행 방식 | 달라지는 점 |
|---|---|
| `run --rm` | 종료 코드를 기록한 뒤 컨테이너를 삭제한다 (runc → 번들 → 레코드) |
| `run -t` | 콘솔 소켓으로 PTY master를 받아 컨테이너가 끝날 때까지 쥐고 있는다. 입력과 출력을 복사하는 고루틴이 master와 터미널을 잇는다. `runc start` 전에 크기를 사용자의 터미널에 맞추고, 창 크기가 바뀔 때마다 따라간다 |
| `run -d` | `Adopt`, `runc create`, `Wait`를 shim이 한다. gocker는 시작 후 ID를 출력하고 바로 반환한다 (아래 그림) |
| `run -d --rm` | 종료 코드를 기록한 뒤 shim이 컨테이너를 삭제한다 |
| `create` + `start` | `run -d`의 앞부분과 `runc start`를 서로 다른 gocker 프로세스가 나눠서 한다 |
| `run -d -t`, `create -t` | `run -t`에서 gocker가 하는 일을 shim이 한다. PTY master를 컨테이너가 끝날 때까지 쥐고 출력을 로그에 기록한다. 입력과 크기는 `attach`로 붙은 사람이 정한다 (아래 그림) |

### 백그라운드 `run -d`

`gocker run -d alpine sh -c 'exit 7'`을 실행했을 때의 순서다. shim은 gocker와 같은 실행 파일이고, 런타임의 같은 코드를 다른 프로세스에서 실행한다.

```mermaid
sequenceDiagram
    participant G as gocker run -d
    participant H as gocker shim
    participant S as store
    participant X as runc

    G->>S: Lock(id), 레코드 저장 (CREATED)
    G->>G: 번들 생성, rootfs 해제, config.json 저장
    G->>H: 새 세션에서 실행, 결과를 기다림
    H->>H: shim.lock 잡기, Adopt()
    H->>X: runc create
    Note over H,X: runc create가 끝나면 init 프로세스는<br/>shim에 입양된다
    H-->>G: 준비 완료 (또는 실패한 이유)
    G->>X: runc start
    G->>S: 레코드 저장 (RUNNING, pid), Unlock(id)
    Note over G: ID를 출력하고 끝난다
    H->>H: 출력을 container.log에 기록
    H->>H: Child(pid), Wait() → 종료 코드 7
    H->>S: 레코드 저장 (STOPPED, exitCode 7)
    Note over H: --rm이면 컨테이너를 삭제한다.<br/>끝나면서 shim.lock이 풀린다
```

### `attach`

위의 컨테이너가 실행되는 동안 다른 gocker가 붙었을 때의 순서다. 가상 터미널이 있는 컨테이너를 예로 들었다. 없으면 입력과 크기를 보내지 않는다.

```mermaid
sequenceDiagram
    participant U as 사용자 터미널
    participant A as gocker attach
    participant H as gocker shim
    participant C as 컨테이너의 PTY

    A->>U: raw 모드로 전환
    A->>H: attach.sock에 접속
    A->>A: 처음에 찾은 컨테이너가 맞는지 레코드를 다시 확인
    A->>H: 터미널 크기
    H->>C: 크기를 한 줄 다르게 바꿨다가 맞춘다
    Note over C: 프로그램이 화면을 다시 그린다
    C-->>H: 출력
    H->>H: container.log에 기록
    H-->>A: 출력 (붙어 있는 모두에게)
    A-->>U: 출력
    U->>A: 키 입력
    A->>H: 키 입력
    H->>C: 키 입력
    alt 컨테이너가 끝남
        H->>H: 종료 코드 기록 (--rm이면 삭제)
        H-->>A: 종료 코드
    else Ctrl+P, Ctrl+Q
        A->>H: 연결을 끊는다
        Note over H,C: 컨테이너는 계속 실행된다
    end
    A->>U: 터미널을 원래대로 되돌림
```

주고받는 메시지는 `[종류 1바이트][길이 4바이트][내용]`이다. 소켓은 내용의 경계를 지켜 주지 않으므로, 이것이 없으면 키 입력과 크기, 출력과 종료 코드를 구분할 수 없다.

## 7. 표준 입출력 연결

| 실행 방식 | 컨테이너 stdin | 컨테이너 stdout / stderr |
|---|---|---|
| `run` (포그라운드) | `/dev/null` | gocker의 stdout/stderr 파일을 그대로 물려준다 |
| `run -i` (포그라운드) | gocker의 stdin 파일을 그대로 물려준다 | 위와 같음 |
| `run -t`, `run -it` | PTY (gocker가 stdin을 master로 복사) | PTY (gocker가 master를 stdout으로 복사) |
| `run -d`, `create` | `/dev/null` | 파이프 둘 (shim이 읽어 `container.log`에 기록하고, 붙어 있는 사람에게도 보낸다) |
| `run -d -t`, `create -t` | PTY (`attach`로 붙은 사람의 입력을 shim이 master에 쓴다) | PTY (shim이 master에서 읽는다. 나머지는 위와 같음) |

TTY가 없는 포그라운드에서는 복사 고루틴을 두지 않고 파일 디스크립터를 직접 물려준다. 컨테이너가 사용자의 터미널이나 파이프에 바로 쓰고, 입력의 끝(EOF)도 자연스럽게 전달된다.

나머지 경로에서는 컨테이너를 맡은 프로세스(gocker 또는 shim)가 출력을 계속 읽어야 한다. 커널은 조금만 쌓아 두므로(PTY 약 19KB, 파이프 64KB), 읽지 않으면 컨테이너가 출력하다가 멈춘다. 자세한 규칙은 [운영 정책](policies.md)의 1.6에 있다.

## 8. 테스트 구조

| 종류 | 위치 | 실행 환경 | 규모 (0.4.1) |
|---|---|---|---|
| 단위 테스트 | 각 패키지의 `*_test.go` | root 불필요. `runtime`은 가짜 runc와 가짜 reaper로, `image`와 `registry`는 가짜 레지스트리로 검증. 터미널은 실제 PTY를, `attach`는 실제 유닉스 소켓을 쓴다 | 하위 테스트 포함 381개 통과. root가 필요한 4개는 따로 실행한다 |
| E2E | [scripts/e2e.sh](../scripts/e2e.sh) | root, 실제 runc, 네트워크 | 124개 케이스 |
| 전체 명령과 플래그 | [scripts/fulltest.sh](../scripts/fulltest.sh) | root, 실제 runc와 containerd. containerd를 잠시 멈춘다 | 322개 테스트 ([0.4.0 결과](phase2-shim-test-report.md)) |
| 실제 공개 이미지 | [scripts/imagetest.sh](../scripts/imagetest.sh) | root, 실제 runc와 레지스트리 | 13개 ([0.4.0 결과](phase2-shim-test-report.md)) |
| 테스트 분리 | [scripts/isolatetest.sh](../scripts/isolatetest.sh) | root, 실제 runc. 위 세 스크립트가 호스트에 있던 컨테이너를 건드리지 않는지 확인한다 | 7개 확인 |
| 테스트 정리 | [scripts/cleanuptest.sh](../scripts/cleanuptest.sh) | root, 모의 명령. 분리에 실패하거나 containerd에서 이름이 겹쳐도 원래 있던 것을 지우지 않는지 확인한다 | 21개 확인 |
| CI | `.github/workflows/e2e.yml` | GitHub Actions, runc 버전 고정 | 테스트 분리와 정리 확인, E2E 실행 |

root가 필요한 위의 세 스크립트는 [scripts/isolate.sh](../scripts/isolate.sh)로 별도 마운트 네임스페이스에서 실행되고, 그 안에서 `/var/lib/gocker`와 `/run/runc`를 빈 폴더로 덮는다. 만든 컨테이너의 ID를 기록해 지우는 대신 이렇게 하면, 목록이 비어 있다고 보는 테스트를 그대로 쓸 수 있고 생성 도중 죽는 컨테이너도 놓치지 않는다. 이미지 폴더만 호스트의 것을 함께 쓴다. 분리하지 못하면 곧바로 끝나고, 컨테이너를 한꺼번에 지우는 함수는 지금 보이는 저장소가 이번 실행이 덮은 것인지 확인한 뒤에만 지운다.

containerd는 분리되지 않는다. 그래서 `fulltest.sh`는 이름이 이미 있으면 실패하는 명령으로 컨테이너와 네임스페이스를 만들고, 성공한 것만 파일에 기록해 두었다가 지운다([scripts/containerd.sh](../scripts/containerd.sh)). 만든 직후 기록하기 전에 죽으면 만든 것이 남을 수 있지만, 원래 있던 것을 지우는 일은 없다.

## 9. Phase 3와의 경계

Phase 3는 namespace, cgroup, rootfs, 네트워크를 직접 조합한다. 지금 구조에서 그 작업이 닿는 곳은 `runtime`이 `runc.RuncClient` 인터페이스로 호출하는 부분이다. 레코드, 상태 머신, 잠금, 롤백, 종료 코드 수거, shim과 `attach`, 로그는 runc에 묶여 있지 않으므로 그대로 쓸 수 있을 것으로 본다. 이것은 구조에서 읽히는 예상이고 아직 검증하지 않았다.
