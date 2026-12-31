# Gocker

Go로 만든 교육용 컨테이너 런타임이다. 공개 레지스트리의 이미지를 직접 내려받아 OCI 번들(`config.json` + `rootfs`)을 만들고, runc를 제어해 컨테이너를 실행한다.

- 상주 데몬이 없다. 명령 한 번이 프로세스 한 번이다. 백그라운드 컨테이너에만 shim이라는 작은 프로세스가 하나씩 붙어, 컨테이너가 끝날 때까지 입출력을 중계하고 출력과 종료 코드를 기록한다.
- 컨테이너 라이프사이클 명령(`create`, `start`, `run`, `stop`, `ps`, `logs`, `attach`, `rm`)은 containerd 없이 동작한다.
- 이미지 명령(`pull`, `images`, `rmi`)은 레지스트리와 직접 통신하고 자체 저장소를 쓴다. 역시 containerd가 필요 없다.
- `exec`와 `version`은 Phase 1에서 만든 containerd 기반 구현을 쓴다.

| 명령 | 설명 | 백엔드 |
|---|---|---|
| [`create`](#gocker-create) | 컨테이너를 만든다 (실행하지 않음) | runc |
| [`start`](#gocker-start) | 만들어 둔 컨테이너를 시작한다 | runc |
| [`run`](#gocker-run) | 컨테이너를 만들고 바로 실행한다 | runc |
| [`stop`](#gocker-stop) | 실행 중인 컨테이너를 중지한다 | runc |
| [`ps`](#gocker-ps) | 컨테이너 목록을 출력한다 | runc |
| [`logs`](#gocker-logs) | 백그라운드 컨테이너의 출력을 보여 준다 | 저장된 로그 |
| [`attach`](#gocker-attach) | 실행 중인 백그라운드 컨테이너에 붙어 출력을 보고 입력한다 | shim |
| [`rm`](#gocker-rm) | 컨테이너를 삭제한다 | runc |
| [`pull`](#gocker-pull) | 이미지를 내려받는다 | 레지스트리, 이미지 저장소 |
| [`images`](#gocker-images) | 내려받은 이미지 목록을 출력한다 | 이미지 저장소 |
| [`rmi`](#gocker-rmi) | 이미지를 삭제한다 | 이미지 저장소 |
| [`exec`](#gocker-exec) | 실행 중인 containerd 컨테이너 안에서 명령을 실행한다 | containerd |
| [`version`](#gocker-version) | 버전 정보를 출력한다 | containerd |

## 문서

| 문서 | 내용 |
|---|---|
| [아키텍처](docs/architecture.md) | 패키지 구조, 의존 규칙, 디스크 레이아웃, 실행 흐름 |
| [상태 모델과 라이프사이클](docs/lifecycle.md) | 상태 전이, 저장된 상태와 관측한 상태, 종료 코드 |
| [설계 결정 기록](docs/decisions.md) | 선택지가 갈린 지점과 고른 이유 |
| [운영 정책](docs/policies.md) | 시그널, 실패 처리, 동시성, 에러 분류 규칙 |
| [0.4.0 테스트 보고서](docs/phase2-shim-test-report.md) | 가장 최근 보고서. 모든 명령어와 플래그(317개), 실제 공개 이미지(13개), 장애 상황과 비용 |
| [이미지 지원 테스트 보고서](docs/phase2-image-test-report.md) | shim을 만들기 전의 결과 (209개) |
| [Phase 2 테스트 보고서](docs/phase2-test-report.md) | 이미지 지원 이전의 결과와 실패 원인 분석 (192개) |

## 환경

| 항목 | 값 |
|---|---|
| OS | Ubuntu 24.04 (Linux 전용) |
| Go | 1.26.6 |
| runc | 필수. `create`, `start`, `run`, `stop`, `ps`, `attach`, `rm`이 사용한다 |
| containerd | `exec`, `version`을 쓸 때만 필요하다 |
| 네트워크 | 이미지를 내려받을 때 필요하다(`pull`, 로컬에 없는 이미지의 `create`와 `run`). HTTPS로 레지스트리에 접속한다 |
| 권한 | root. runc 실행과 `/var/lib/gocker` 접근에 필요하다 |

### 외부 패키지

1. github.com/containerd/containerd/v2
2. github.com/containerd/errdefs
3. github.com/containerd/platforms
4. github.com/distribution/reference
5. github.com/moby/sys/signal
6. github.com/opencontainers/go-digest
7. github.com/opencontainers/image-spec
8. github.com/opencontainers/runtime-spec
9. golang.org/x/sync
10. golang.org/x/sys
11. golang.org/x/term

## 준비

### runc와 containerd 설치

```bash
sudo apt install -y runc containerd
```

### rootfs 아카이브 (선택)

이미지 대신 로컬 rootfs 아카이브로도 컨테이너를 만들 수 있다(`--rootfs`). 네트워크가 없는 환경이나 직접 만든 rootfs를 시험할 때 쓴다. E2E 테스트에는 아래 파일이 필요하다.

```bash
mkdir -p assets
```

```bash
curl -fsSL -o assets/alpine-minirootfs.tar.gz https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/x86_64/alpine-minirootfs-3.20.3-x86_64.tar.gz
```

### 빌드

```bash
go build -o gocker .
```

다른 곳에 설치한 gocker를 새 버전으로 바꿀 때는 `install`이나 `mv`를 쓴다. 백그라운드 컨테이너가 실행 중이면 shim이 그 파일을 실행하고 있어서, `cp`로 덮어쓰면 `Text file busy`로 실패한다. 이미 실행 중인 shim은 예전 버전으로 끝까지 동작한다.

```bash
sudo install -m 755 gocker /usr/local/bin/gocker
```

## 빠른 시작

```bash
sudo ./gocker run --rm alpine echo "Hello Gocker"
```

```bash
sudo ./gocker run -it --rm alpine sh
```

```bash
sudo ./gocker run -d -t --name shell alpine sh
sudo ./gocker attach shell
```

```bash
sudo ./gocker run -d --name my-box alpine sleep 300
```

```bash
sudo ./gocker run -d --name db -e POSTGRES_PASSWORD=secret postgres
```

```bash
sudo ./gocker ps -a
```

```bash
sudo ./gocker stop my-box
```

```bash
sudo ./gocker rm my-box
```

## 공통 규칙

### 이미지 인자

`create`와 `run`의 첫 번째 인자는 항상 이미지다. 이름은 Docker와 같은 규칙으로 해석하고([`pull`](#gocker-pull) 참고), 이미지 ID의 앞부분(4자 이상)으로도 지정할 수 있다.

- 로컬에 없는 이미지는 자동으로 내려받는다. 진행 상황은 표준 에러로 출력하므로, 표준 출력에는 컨테이너의 출력이나 ID만 나온다.
- 로컬에 있으면 레지스트리에 새 버전이 있어도 다시 받지 않는다. 갱신하려면 `gocker pull`을 실행한다.
- 명령을 주지 않으면 이미지에 지정된 명령을 실행한다. 명령을 주면 이미지의 `Cmd`를 대신하고, `Entrypoint`는 그대로 앞에 붙는다.
- `--rootfs`를 주면 이미지 대신 로컬 아카이브를 쓴다. 이때 남은 인자는 모두 명령이고, 명령이 없으면 `/bin/sh`를 실행한다.
- 플래그는 이미지 앞에 써야 한다. 이미지 뒤의 플래그는 컨테이너 명령의 인자가 된다.

### 컨테이너 지정

`start`, `stop`, `logs`, `attach`, `rm`은 컨테이너를 세 가지 방법으로 지정할 수 있다.

| 방법 | 예 |
|---|---|
| 전체 ID (12자리) | `3f9a1c0b7e2d` |
| 이름 | `my-box` |
| ID의 앞부분 (4자 이상) | `3f9a` |

여러 컨테이너에 일치하면 실행하지 않고 에러를 낸다. 여러 대상을 한 번에 주면 앞에서부터 처리하고, 하나가 실패하면 그 지점에서 멈춘다.

### 상태

| 상태 | 뜻 |
|---|---|
| `CREATED` | 만들어졌고 아직 시작하지 않았다 |
| `RUNNING` | 실행 중이다 |
| `STOPPED` | 끝났다. 다시 시작할 수 없고 삭제만 할 수 있다 |

### 저장 위치

| 경로 | 내용 |
|---|---|
| `/var/lib/gocker/state/` | 컨테이너 레코드(`<id>.json`)와 잠금 파일 |
| `/var/lib/gocker/containers/<id>/` | OCI 번들(`config.json`, `rootfs/`), 로그(`container.log`, `runc.log`, `shim.log`), `attach`가 접속하는 소켓(`attach.sock`). `containers/`에는 root만 들어갈 수 있다 |
| `/var/lib/gocker/images/` | 내려받은 이미지 (OCI Image Layout) |

---

## gocker create

이미지로 컨테이너를 만든다. 실행은 하지 않는다. 성공하면 컨테이너 ID를 출력한다.

### Usage

```bash
gocker create [OPTIONS] IMAGE [COMMAND] [ARG...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `--name` | 컨테이너 이름. 다른 컨테이너와 겹칠 수 없다 |
| `--hostname` | 컨테이너 호스트명 (기본값: `gocker`) |
| `-e KEY=VALUE` | 환경 변수. 여러 번 쓸 수 있다. `-e KEY`처럼 이름만 쓰면 현재 셸의 값을 전달한다 |
| `-w` | 컨테이너 안의 작업 디렉터리. 절대 경로여야 하고, 없으면 만들어진다 |
| `--entrypoint` | 이미지의 Entrypoint 대신 실행할 명령. 인자는 명령어 자리에 쓴다 |
| `--rootfs` | 이미지 대신 쓸 로컬 rootfs 아카이브 경로. 지정하면 남은 인자는 모두 명령이다 |
| `-t` | 가상 터미널(TTY) 할당 |
| `-h` | 도움말 출력 |

### Examples

```bash
gocker create --name my-box alpine sleep 300
```

```bash
gocker create --rootfs assets/alpine-minirootfs.tar.gz sh
```

### 동작 방식

1. 이미지를 찾는다. 로컬에 없으면 내려받는다.
2. 컨테이너 ID(12자리 16진수)를 만든다.
3. 레코드를 `CREATED` 상태로 저장한다. 이름이 있으면 중복을 검사한다.
4. 번들 디렉터리를 만들고 이미지의 레이어를 차례로 푼다.
5. 이미지 설정과 플래그를 합쳐 OCI 런타임 명세(`config.json`)를 만든다.
6. 컨테이너를 끝까지 맡을 shim 프로세스를 띄운다. shim이 `runc create`를 실행하고, 컨테이너의 출력을 기록하고, 컨테이너가 끝나면 종료 코드를 남긴다. `-t`면 가상 터미널도 shim이 유지한다.

도중에 실패하면 만든 것을 역순으로 되돌린다. 컨테이너의 출력은 [`gocker logs`](#gocker-logs)로 볼 수 있고, 시작한 뒤에는 [`gocker attach`](#gocker-attach)로 붙을 수 있다.

---

## gocker start

`create`로 만들어 둔 컨테이너를 시작한다. 백그라운드로 실행되며 시작한 컨테이너를 한 줄씩 출력한다.

### Usage

```bash
gocker start CONTAINER [CONTAINER...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `-h` | 도움말 출력 |

### Examples

```bash
gocker start my-box
```

```bash
gocker start my-box 3f9a1c0b7e2d
```

### 동작 방식

1. 컨테이너의 현재 상태를 확인한다. `CREATED`일 때만 시작한다.
2. `runc start`를 실행한다.
3. 레코드를 `RUNNING`으로 바꾸고 PID를 기록한다.

이미 실행 중이거나 `STOPPED`인 컨테이너는 시작할 수 없다.

---

## gocker run

컨테이너를 만들고 바로 실행한다. `create`와 `start`를 한 번에 한다.

### Usage

```bash
gocker run [OPTIONS] IMAGE [COMMAND] [ARG...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `--name` | 컨테이너 이름. 다른 컨테이너와 겹칠 수 없다 |
| `-d` | 백그라운드로 실행한다. 컨테이너 ID를 출력하고 바로 반환한다 |
| `--rm` | 컨테이너가 끝나면 자동으로 삭제한다. 저장된 로그도 함께 사라진다 |
| `-t` | 가상 터미널(TTY) 할당 |
| `-i` | 표준 입력을 컨테이너에 연결한다. `-d`에서는 무시된다 |
| `-it` | `-i -t`와 같다 |
| `--hostname` | 컨테이너 호스트명 (기본값: `gocker`) |
| `-e KEY=VALUE` | 환경 변수. 여러 번 쓸 수 있다. `-e KEY`처럼 이름만 쓰면 현재 셸의 값을 전달한다 |
| `-w` | 컨테이너 안의 작업 디렉터리. 절대 경로여야 하고, 없으면 만들어진다 |
| `--entrypoint` | 이미지의 Entrypoint 대신 실행할 명령. 인자는 명령어 자리에 쓴다 |
| `--rootfs` | 이미지 대신 쓸 로컬 rootfs 아카이브 경로. 지정하면 남은 인자는 모두 명령이다 |
| `-h` | 도움말 출력 |

### Examples

```bash
gocker run --rm alpine echo "Hello Gocker"
```

```bash
gocker run -it --rm alpine sh
```

```bash
gocker run -d --name my-box alpine sleep 300
```

```bash
gocker run -d --rm --name job alpine sleep 60
```

```bash
echo hello | gocker run -i --rm alpine cat
```

```bash
gocker run --rm -e GREETING=hi -w /tmp alpine sh -c 'echo $GREETING; pwd'
```

### 실행 방식별 동작

| 실행 방식 | 표준 입력 | 출력 | 종료 코드 |
|---|---|---|---|
| 포그라운드 (기본) | 연결하지 않음 | 현재 터미널 | 컨테이너의 종료 코드 |
| `-i` | gocker의 표준 입력 | 현재 터미널 | 컨테이너의 종료 코드 |
| `-t`, `-it` | 가상 터미널 | 가상 터미널 | 컨테이너의 종료 코드 |
| `-d` | 연결하지 않음 | 저장 ([`logs`](#gocker-logs)로 확인) | 0 (컨테이너의 종료 코드는 `ps -a`로 확인) |
| `-d -t` | 가상 터미널 ([`attach`](#gocker-attach)로 붙어서 입력) | 위와 같음 | 위와 같음 |

`-t`로 만든 가상 터미널은 사용자의 터미널과 크기가 같다. 실행하는 동안 창 크기를 바꾸면 컨테이너 안의 프로그램에도 전달된다. `-d -t`는 `attach`로 붙었을 때부터 그렇다.

### 종료 코드

포그라운드 `run`은 컨테이너가 끝날 때까지 기다린 뒤 컨테이너의 종료 코드로 끝난다.

| 컨테이너 | gocker의 종료 코드 |
|---|---|
| N으로 종료 | N |
| 시그널로 종료 | 128 + 시그널 번호 (SIGKILL이면 137) |

종료 코드는 레코드에도 기록되고 `ps -a`의 `EXIT CODE` 열에 나온다. `run -d`와 `create`로 만든 컨테이너는 shim이 기록한다.

### 실행 중 Ctrl+C

포그라운드 `run` 중에 gocker가 SIGINT나 SIGTERM을 받거나 터미널 창이 닫히면(SIGHUP) 컨테이너를 중지한다. `gocker run -t ... | head`처럼 출력을 받던 쪽이 먼저 끝났을 때도 같다.

1. 컨테이너에 종료 신호(기본 SIGTERM)를 보낸다.
2. 2초 안에 끝나지 않으면 SIGKILL을 보낸다.
3. 컨테이너의 종료 코드로 끝난다. `--rm`이면 그 전에 컨테이너를 삭제한다.

터미널 창을 닫아도 계속 실행하려면 `-d`를 쓴다. `nohup`으로 실행한 `run`도 창이 닫힐 때 멈추지 않는다.

`-t`에서 키보드로 누른 Ctrl+C는 컨테이너 안의 프로세스에 SIGINT로 전달된다.

### 동작 방식

1. 포그라운드면 gocker를 child subreaper로 지정한다. 컨테이너 프로세스의 종료 상태를 직접 수거하기 위해서다. `-d`면 shim이 이 일을 맡는다.
2. `create`와 같은 순서로 컨테이너를 만든다 (레코드 → 번들 → `runc create`).
3. `runc start`를 실행한다. 실패하면 컨테이너를 삭제한다.
4. `-d`면 ID를 출력하고 반환한다. 나머지는 shim이 이어서 한다.
5. 컨테이너가 끝날 때까지 기다리고, 레코드에 `STOPPED`와 종료 코드를 기록한다.
6. `--rm`이면 컨테이너를 삭제한다.

---

## gocker stop

실행 중인 컨테이너를 중지한다. 중지한 컨테이너를 한 줄씩 출력한다.

### Usage

```bash
gocker stop [OPTIONS] CONTAINER [CONTAINER...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `-t` | 종료 신호 뒤 종료를 기다리는 시간 (초, 기본값: `10`). 1 이상이어야 한다 |
| `-h` | 도움말 출력 |

### Examples

```bash
gocker stop my-box
```

```bash
gocker stop -t 5 my-box
```

```bash
gocker stop my-box my-other-box
```

### 동작 방식

1. 컨테이너가 이미 끝났으면 신호를 보내지 않고 레코드만 `STOPPED`로 맞춘다.
2. 종료 신호를 보낸다. 기본은 SIGTERM이고, 이미지가 `StopSignal`을 지정했으면 그 신호다.
3. `-t` 시간 동안 종료를 기다린다.
4. 끝나지 않으면 SIGKILL을 보내고, 실제로 끝났는지 확인한다.
5. 종료를 확인하면 레코드를 `STOPPED`로 바꾼다.
6. 컨테이너를 맡은 프로세스(백그라운드면 shim, 포그라운드면 `gocker run`)가 종료 코드를 기록할 때까지 기다린 뒤 반환한다. `--rm`으로 만든 컨테이너면 삭제까지 끝나 있다.

종료를 확인하지 못하면(대기 중 Ctrl+C, runc 조회 실패 등) 에러를 반환하고 레코드를 바꾸지 않는다. 이미 `STOPPED`인 컨테이너에 다시 호출해도 성공한다.

---

## gocker ps

컨테이너 목록을 출력한다. 기본은 실행 중인 컨테이너만 보여 준다.

### Usage

```bash
gocker ps [OPTIONS]
```

### Options

| 옵션 | 설명 |
|---|---|
| `-a`, `--all` | 모든 상태의 컨테이너를 보여 준다 |
| `-q` | 컨테이너 ID만 출력한다 |
| `-h` | 도움말 출력 |

`-a`와 `-q`를 함께 쓰려면 `-a -q`로 따로 써야 한다. `-aq`처럼 묶어 쓸 수 없다.

### Examples

```bash
gocker ps
```

```bash
gocker ps -a
```

```bash
gocker ps -a -q
```

### 출력

```
CONTAINER ID  NAME    STATUS   PID    EXIT CODE  CREATED         COMMAND
3f9a1c0b7e2d  my-box  RUNNING  12345  -          10 seconds ago  sleep 300
c8a19d3f10be  job     STOPPED  -      7          2 minutes ago   sh -c exit 7
```

`EXIT CODE`는 끝난 컨테이너의 종료 코드다. 아직 끝나지 않았거나 알 수 없으면 `-`다.

### 동작 방식

1. 저장된 레코드를 모두 읽는다.
2. 컨테이너마다 `runc state`로 실제 상태를 확인해 반영한다.
3. `-a`가 없으면 `RUNNING`만 남긴다.

`ps`는 레코드를 고치지 않는다. 호스트가 재부팅되었거나 shim이 강제로 죽어 레코드가 `RUNNING`으로 남은 경우에도, 레코드와 관계없이 실제 상태(`STOPPED`)를 보여 준다.

---

## gocker logs

백그라운드 컨테이너(`run -d`, `create`)가 남긴 출력을 처음부터 보여 준다. 컨테이너가 끝났어도 삭제하기 전에는 볼 수 있다.

### Usage

```bash
gocker logs [OPTIONS] CONTAINER
```

### Options

| 옵션 | 설명 |
|---|---|
| `-f`, `--follow` | 컨테이너가 끝날 때까지 새 출력을 이어서 보여 준다. Ctrl+C로 그만 봐도 컨테이너는 계속 실행된다 |
| `-t`, `--timestamps` | 줄마다 앞에 시각(UTC)을 붙인다 |
| `-h` | 도움말 출력 |

### Examples

```bash
gocker logs my-box
```

```bash
gocker logs -f -t my-box
```

### 출력

컨테이너가 표준 출력으로 내보낸 것은 표준 출력으로, 표준 에러로 내보낸 것은 표준 에러로 나온다. 가상 터미널(`-t`)이 있는 컨테이너는 둘을 구분할 수 없어 모두 표준 출력으로 나온다.

포그라운드 `run`의 출력은 터미널로 바로 가고 저장하지 않으므로, 그 컨테이너에 `logs`를 쓰면 로그가 없다고 알린다.

### 저장 형식

로그는 `/var/lib/gocker/containers/<id>/container.log`에 있다. 출력 한 줄이 파일의 한 줄이고, 쿠버네티스가 컨테이너 런타임에 요구하는 로그 형식(CRI)과 같다. root로 실행한 다른 프로그램이 이 파일을 직접 읽어도 된다.

```
2026-12-22T09:15:30.123456789Z stdout F server started
2026-12-22T09:15:31.004215377Z stderr F cannot open config, using defaults
2026-12-22T09:15:31.950112048Z stdout P Loading...
```

| 칸 | 내용 |
|---|---|
| 시각 | shim이 출력을 받은 때. UTC이고 나노초까지 적는다 |
| 출처 | `stdout` 또는 `stderr` |
| `F` 또는 `P` | `F`는 줄이 끝났다는 뜻이다. `P`는 줄바꿈 없이 나온 출력이고, 같은 출처의 다음 줄이 이어진다 |
| 내용 | 나머지 전부 |

---

## gocker attach

실행 중인 백그라운드 컨테이너(`run -d`, `create` 뒤의 `start`)에 붙는다. 붙은 뒤에 나오는 출력을 보여 주고, 가상 터미널(`-t`)이 있는 컨테이너에는 입력도 전달한다.

### Usage

```bash
gocker attach CONTAINER
```

### Examples

```bash
gocker run -d -t --name box alpine sh
gocker attach box
```

### 빠져나오기

컨테이너를 그대로 두고 나오는 방법은 가상 터미널이 있는지에 따라 다르다.

| 컨테이너 | 빠져나오는 방법 | Ctrl+C를 누르면 |
|---|---|---|
| `-t`로 만듦 | Ctrl+P와 Ctrl+Q를 차례로 누른다 | 컨테이너 안의 프로그램에 전달된다 |
| `-t` 없이 만듦 | Ctrl+C를 누른다 | 빠져나온다. 컨테이너는 계속 실행된다 |

터미널 창을 닫거나 네트워크가 끊겨도 컨테이너는 계속 실행된다. 다시 붙으면 된다.

### 종료 코드

| 상황 | gocker의 종료 코드 |
|---|---|
| 붙어 있는 동안 컨테이너가 끝남 | 컨테이너의 종료 코드 |
| 컨테이너를 두고 빠져나옴 | 0 |
| 붙지 못했거나 연결이 끊김 | 1 |

### 동작 방식

1. 컨테이너를 맡은 shim이 열어 둔 유닉스 소켓(`attach.sock`)에 접속한다. root만 접속할 수 있다.
2. 가상 터미널이 있으면 크기를 사용자의 터미널에 맞춘다. 이때 컨테이너의 프로그램이 화면을 다시 그리므로 셸의 프롬프트가 바로 보인다.
3. shim이 컨테이너의 출력을 보내 주고, 사용자의 입력과 창 크기를 컨테이너에 전달한다.
4. 컨테이너가 끝나면 shim이 종료 코드를 알려 준다. 이때는 종료 코드가 이미 기록되어 있고, `--rm`이면 컨테이너가 지워져 있다.

- 여러 명이 동시에 붙을 수 있다. 모두 같은 출력을 보고 같은 터미널에 입력한다. 크기는 마지막에 바꾼 사람을 따른다.
- 붙기 전에 나온 출력은 [`logs`](#gocker-logs)로 본다. 붙어 있는 동안의 출력도 로그에 그대로 남는다.
- 포그라운드 `run`으로 실행 중인 컨테이너에는 붙을 수 없다. 맡은 shim이 없기 때문이다.

---

## gocker rm

컨테이너를 삭제한다. 삭제한 컨테이너를 한 줄씩 출력한다.

### Usage

```bash
gocker rm [OPTIONS] CONTAINER [CONTAINER...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `-f`, `--force` | 실행 중인 컨테이너를 강제로 삭제한다 |
| `-h` | 도움말 출력 |

### Examples

```bash
gocker rm my-box
```

```bash
gocker rm -f my-box
```

```bash
gocker rm box1 box2 box3
```

### 동작 방식

1. 컨테이너가 `RUNNING`이면 `-f`가 없을 때 거부한다.
2. runc 컨테이너를 삭제한다 (`-f`면 `runc delete --force`).
3. 번들 디렉터리를 삭제한다.
4. 레코드를 삭제한다.

도중에 실패하면 거기서 멈추고 레코드를 남긴다. 다시 `rm`을 실행하면 남은 것을 정리한다. 삭제한 컨테이너의 이름은 다시 쓸 수 있다.

---

## gocker pull

공개 레지스트리에서 이미지를 내려받아 로컬 이미지 저장소에 넣습니다. containerd는 필요하지 않습니다.

### Usage

```bash
gocker pull [OPTIONS] IMAGE
```

이미지 이름은 Docker와 같은 규칙으로 해석합니다.

| 입력 | 해석 |
|---|---|
| `nginx` | `docker.io/library/nginx:latest` |
| `grafana/grafana:11.0.0` | `docker.io/grafana/grafana:11.0.0` |
| `quay.io/prometheus/prometheus` | `quay.io/prometheus/prometheus:latest` |
| `nginx@sha256:...` | 그 digest의 이미지. 태그를 함께 적으면 태그는 무시한다 |

### Options

| 옵션 | 설명 |
|---|---|
| `--platform` | 내려받을 이미지의 플랫폼을 지정합니다. 예: `linux/amd64`, `linux/arm64` (기본값: 호스트의 플랫폼) |
| `-h` | `pull` 명령어의 도움말을 출력합니다. |

### Examples

```bash
gocker pull nginx
```

```bash
gocker pull quay.io/prometheus/prometheus:latest
```

```bash
gocker pull --platform=linux/arm64 busybox
```

### 동작 방식

1. 레지스트리에 매니페스트를 요청합니다. 인증이 필요하다고 답하면 응답이 알려 준 주소에서 익명 토큰을 발급받습니다.
2. 여러 플랫폼을 지원하는 이미지면 지정한 플랫폼의 매니페스트를 고릅니다.
3. 이미지 설정과 레이어를 내려받습니다. 레이어는 최대 3개씩 동시에 받고, 이미 있는 레이어는 받지 않습니다.
4. 내용의 크기와 digest를 검증합니다. 일치하지 않으면 저장하지 않습니다.
5. 모두 저장한 뒤 마지막에 이름을 붙입니다. 도중에 실패하거나 취소하면 이미지가 목록에 나타나지 않고, 다시 받을 때 이미 받은 레이어를 재사용합니다.

같은 이름을 다시 받아 내용이 바뀌면 새 이미지로 교체하고, 이전 이미지만 쓰던 레이어는 지웁니다. 한 이름은 한 플랫폼의 이미지만 가리킵니다.

---

## gocker images

로컬 이미지 저장소에 있는 이미지 목록을 출력합니다.

### Usage

```bash
gocker images [OPTIONS]
```

### Options

| 옵션 | 설명 |
|---|---|
| `--name` | 이미지 이름, 태그, 레지스트리의 부분 일치 필터입니다. 대소문자를 구분하지 않습니다. 예: `nginx`, `docker` |
| `--platform` | 이 플랫폼의 이미지만 출력합니다. 예: `linux/amd64`, `linux/arm64` |
| `-h` | `images` 명령어의 도움말을 출력합니다. |

### Examples

```bash
gocker images
```

```bash
gocker images --name=nginx
```

```bash
gocker images --platform=linux/amd64
```

### 출력

| 열 | 내용 |
|---|---|
| `REPOSITORY` | 태그까지 포함한 전체 이름 |
| `IMAGE ID` | 이미지 설정 digest의 앞 12자리. 이름이 달라도 내용이 같으면 같다 |
| `SIZE` | 내려받은 크기. 압축된 상태라 컨테이너의 rootfs보다 작다 |
| `PLATFORM STATUS` | 이미지의 플랫폼과 호스트에서 실행할 수 있는지 여부 |

---

## gocker rmi

로컬 이미지를 삭제합니다.

### Usage

```bash
gocker rmi IMAGE [IMAGE...]
```

이미지는 이름 또는 이미지 ID(앞 4자리 이상)로 지정합니다. 한 이미지에 이름이 여러 개면 이름으로 지정해야 합니다.

### Examples

```bash
gocker rmi nginx:latest
```

```bash
gocker rmi 55a13bb4bd5f
```

### 동작 방식

1. 목록에서 이름을 뺍니다.
2. 남은 이미지 중 어느 것도 쓰지 않는 레이어를 지우고, 확보한 크기를 출력합니다.

- 컨테이너는 자기 rootfs를 따로 가지고 있으므로, 이미지를 지워도 이미 만든 컨테이너에는 영향이 없습니다.
- 다른 gocker가 이미지를 받는 중이면 레이어를 지우지 않고 넘어갑니다(`0 B 확보`). 남은 레이어는 다음 `rmi`가 지웁니다.

---

## gocker exec

실행 중인 컨테이너 내부에서 새로운 프로세스(명령어)를 실행합니다.

> [!NOTE]
> `exec`는 아직 containerd 컨테이너만 대상으로 합니다. `gocker run`이나 `gocker create`로 만든 컨테이너에는 쓸 수 없습니다. 이후 `runc exec`로 확장할 예정입니다.

### Usage

```bash
gocker exec [OPTIONS] CONTAINER COMMAND [ARG...]
```

### Options

| 옵션 | 설명 |
|---|---|
| `-it` | 대화형 가상 터미널을 할당합니다. (`-i`와 `-t` 동시 적용) |
| `-i` | 표준 입력(stdin)을 유지합니다. |
| `-t` | 가상 터미널(TTY)을 할당합니다. |
| `-d` | 명령어를 백그라운드(Detach) 모드로 실행합니다. |
| `--ns` | 네임스페이스를 지정합니다. (기본값: `default`) |
| `-h` | `exec` 명령어의 도움말을 출력합니다. |

### Examples

```bash
gocker exec -it my-nginx sh
```

```bash
gocker exec my-nginx ls -la /etc/nginx
```

```bash
gocker exec -d my-nginx touch /tmp/gocker.log
```

### 동작 방식

`gocker exec`는 containerd의 Task Exec API를 사용하여 이미 실행 중인 컨테이너의 네임스페이스 안에서 새로운 프로세스를 생성합니다.

1. 대상 컨테이너와 Task를 로드하여 컨테이너가 실행 중(`Running`)인지 확인합니다.
2. 기존 컨테이너의 프로세스 Spec을 복제하고, 전달된 명령어(`COMMAND [ARG...]`) 및 TTY 설정을 반영합니다.
3. I/O 스트림 및 터미널 모드를 구성합니다.
   - **백그라운드(`-d`)**: `cio.NullIO`를 사용합니다.
   - **포그라운드/대화형**: 표준 입출력(`os.Stdin`, `os.Stdout`, `os.Stderr`)을 연결합니다. TTY 모드이며 백그라운드가 아닌 경우, 로컬 터미널을 원시 모드(`term.MakeRaw`)로 전환하여 사용자의 키 입력(Ctrl+C, 화살표 키 등)이 컨테이너 내부 프로세스로 그대로 전달되도록 합니다.
4. 임의의 Exec ID(`exec-<random>`)로 프로세스를 생성(`task.Exec`)하고 시작(`Start`)합니다.
5. 백그라운드 실행이 아닌 경우 프로세스가 종료될 때까지 대기(`Wait`)하고, 종료 코드를 반환한 후 exec 프로세스를 정리(`Delete`)합니다.

---

## gocker version

gocker의 버전과 containerd 데몬의 버전 및 리비전 정보를 출력합니다.

### Usage

```bash
gocker version
```

### 동작 방식

gocker 버전을 먼저 출력한 뒤, containerd 클라이언트의 `Version(ctx)` API로 데몬의 버전(`Version`)과 Git 리비전(`Revision`)을 가져와 출력합니다. containerd에 연결할 수 없으면 gocker 버전만 출력하고 성공으로 끝납니다.

---

## 알려진 한계

| 항목 | 현재 동작 |
|---|---|
| 포그라운드 `run -it` | 도중에 컨테이너를 두고 빠져나올 수 없다. 그러려면 `run -d -t`로 실행하고 `attach`로 붙는다 |
| `attach`에서 Ctrl+P (셸의 이전 명령) | 빠져나오는 키의 앞부분이라, 다음 키를 누를 때 함께 전달된다 |
| `attach`로 붙은 사람이 출력을 받지 않음 (gocker를 Ctrl+Z로 멈춤, 네트워크가 끊김 등) | 컨테이너의 출력도 한 번 최대 3초 멈춘다. 그 뒤에는 그 사람만 끊는다 |
| 화면 전체를 쓰는 프로그램(`vi`, `top`)에서 빠져나옴 | 그 화면이 터미널에 남는다. `reset`으로 지운다 |
| shim이 강제로 죽은 컨테이너 | 계속 실행되고 `stop`, `rm`도 되지만, 그 뒤의 출력과 종료 코드는 남지 않는다. 컨테이너의 출력이 실패하므로 그것을 오류로 다루는 프로그램은 끝날 수 있다. `--rm`이어도 지워지지 않는다 |
| 로그 파일 | 크기 제한이 없다. 출력이 많은 컨테이너를 오래 실행하면 디스크를 계속 쓴다 |
| 중지된 컨테이너 | 다시 시작할 수 없다 |
| 포그라운드 `run`을 Ctrl+Z로 멈춰 둔 채 `stop`이나 `rm -f` | 컨테이너는 중지되거나 삭제되지만, `gocker run`이 할 일을 마치지 못하므로 5초(`--rm`이면 1분)를 기다린 뒤 에러로 끝난다. `fg`로 다시 움직이면 남은 일을 마친다 |
| 포그라운드 `run` 중 SIGINT | 컨테이너에는 종료 신호(기본 SIGTERM)로 전달된다 |
| Ctrl+C 뒤 유예 시간(2초) 중에 한 번 더 Ctrl+C | gocker가 즉시 끝나고 컨테이너가 남을 수 있다 |
| 네트워크 | 컨테이너는 외부와 통신할 수 없고, 호스트에서 컨테이너에 접속할 수도 없다 |
| 이미지의 `User` | 따르지 않고 root로 실행한다. 경고를 출력한다. elasticsearch처럼 root 실행을 스스로 거부하는 이미지는 쓸 수 없다 |
| 디스크 | 컨테이너마다 이미지의 파일을 복사한다. 큰 이미지는 생성에 시간이 걸린다 |
| `-ti`, `-aq` 같은 묶은 플래그 | 지원하지 않는다 |
| 이미지와 rootfs 아카이브 | 신뢰할 수 있는 것만 써야 한다. 컨테이너 프로세스가 root로 실행되고 user namespace와 seccomp가 없다 |
| `exec` | containerd 컨테이너만 대상이다. `exec -i`는 입력이 끝나도 끝나지 않는다 |
| 환경 변수(`-e`) | `config.json`에 평문으로 저장된다. 파일은 root만 읽을 수 있지만, 비밀번호를 넘길 때는 주의해야 한다 |
| `pull` | 공개 이미지만 받을 수 있다. 로그인이 필요한 이미지, HTTP나 자체 서명 인증서를 쓰는 레지스트리는 지원하지 않는다 |

## 테스트

단위 테스트는 root 권한 없이 실행할 수 있다.

```bash
go test ./...
```

E2E 테스트는 root 권한과 runc, `script(1)`, 네트워크, `assets/alpine-minirootfs.tar.gz`가 필요하다. 먼저 빌드한 뒤 실행한다.

```bash
sudo bash scripts/e2e.sh
```

모든 명령어와 플래그를 확인하는 전체 테스트(322개)는 containerd와 `jq`도 필요하다. **테스트 도중 containerd를 잠시 멈추고, 받아 둔 `alpine`과 `busybox` 이미지를 지우므로** 테스트 전용 호스트에서 실행하는 것이 좋다. 6분쯤 걸린다. [0.4.0 테스트 보고서](docs/phase2-shim-test-report.md)에 317개의 결과가 있다. 그 뒤에 포그라운드 컨테이너의 `stop`과 `rm -f`를 확인하는 5개를 더했다.

```bash
sudo bash scripts/fulltest.sh
```

실제 공개 이미지(nginx, postgres, mysql, grafana 등)를 실행해 보는 테스트는 `jq`, `curl`, `nsenter`가 필요하다. 처음에는 이미지 약 1.6GB를 내려받는다.

```bash
sudo bash scripts/imagetest.sh
```

세 스크립트는 호스트의 컨테이너와 분리된 저장소에서 실행되므로, 이미 있던 컨테이너를 건드리지 않는다([scripts/isolate.sh](scripts/isolate.sh)). 이미지는 다시 받지 않도록 호스트의 것을 함께 쓴다. `e2e.sh`와 `fulltest.sh`는 `rmi`를 확인하면서 `quay.io/prometheus/busybox`를 지우고, `fulltest.sh`는 Docker Hub의 `busybox`도 지운다. containerd는 분리되지 않으므로 이번 실행이 만든 컨테이너와 네임스페이스만 기록해 두었다가 지운다([scripts/containerd.sh](scripts/containerd.sh)).

분리가 잘 되는지, 준비에 실패하거나 이름이 겹쳐도 원래 있던 것을 지우지 않는지는 아래 두 명령으로 확인한다. 각각 15초쯤 걸린다. 하나씩 차례로 실행한다.

```bash
sudo bash scripts/isolatetest.sh
```

```bash
sudo bash scripts/cleanuptest.sh
```
