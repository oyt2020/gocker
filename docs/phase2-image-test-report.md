# Gocker 이미지 지원 테스트 결과 보고서

- 테스트 일자: 2026-12-22
- 대상: `phase2_image` 브랜치. 전체 명령과 실제 이미지는 커밋 `b73671a`, E2E는 `b650000`에서 실행했다. 두 커밋의 차이는 E2E 스크립트 한 줄뿐이다.
- 방식: GCP VM에서 root 권한으로 실제 레지스트리, runc, containerd를 써서 실행
- 이전 보고서: [Phase 2 전체 명령어 테스트](phase2-test-report.md) (2026-11-19, 이미지 지원 이전)
- 관련 문서: [아키텍처](architecture.md), [설계 결정 기록](decisions.md), [운영 정책](policies.md)

## 1. 요약

| 테스트 | 스크립트 | 결과 |
|---|---|---|
| 단위 테스트 | `go test ./...` | 하위 테스트 포함 213개 통과. root가 필요한 1개는 따로 실행해 통과 |
| 경쟁 상태 검사 | `go test -race ./...` | 통과 |
| E2E | [scripts/e2e.sh](../scripts/e2e.sh) | 58개 모두 통과 |
| 전체 명령과 플래그 | [scripts/fulltest.sh](../scripts/fulltest.sh) | 209개 중 성공 202, 실패 3, 관찰 4 |
| 실제 공개 이미지 | [scripts/imagetest.sh](../scripts/imagetest.sh) | 13개 모두 통과 |

### 이전 보고서와 비교

| | 이전 (`e8bf747`) | 이번 |
|---|---:|---:|
| 테스트 | 192 | 209 |
| 성공 | 174 | 202 |
| 실패 | 13 | 3 |
| 관찰 | 5 | 4 |

- **실패가 10개 줄었다.** 서브커맨드의 `-h`가 종료 코드 1로 끝나던 문제 9개와, 짧은 이미지 이름을 받지 못하던 문제 1개가 해결되었다.
- **나빠진 것은 없다.** 성공에서 실패로 바뀐 테스트는 없다.
- **내용이 바뀐 테스트가 있다.** 이미지를 생략하는 사용법이 없어져 C03, C04, C15, C22, R26은 새 규칙을 확인한다. D02~D06, D14, X05는 containerd 대신 새 이미지 저장소를 확인한다.

## 2. 테스트 환경

| 항목 | 값 |
|---|---|
| 호스트 | GCP e2-standard-2 (2 vCPU, 메모리 7.7 GiB), Ubuntu 24.04.5 LTS, x86_64 |
| 커널 / cgroup | 7.0.0-1021-gcp / cgroup v2 |
| Go | 1.26.6 |
| runc | 1.3.4-0ubuntu1~24.04.1 |
| containerd | 2.2.1 (`exec`, `version` 테스트에만 사용) |

## 3. 실제 공개 이미지

이미지를 이름으로 실행했다. 서비스는 준비되었다는 로그를 확인하고, 가능하면 컨테이너의 네트워크 안에서 HTTP로 요청한 뒤, `gocker stop`으로 끝내 정상 종료 로그가 남는지 확인했다. 두 개씩 동시에 실행한 시간이며, rootfs를 복사하는 시간이 들어 있다.

| 이미지 | 준비까지 | HTTP | 종료 신호 | 종료까지 |
|---|---:|---|---|---:|
| nginx | 3.9초 | 200 | SIGQUIT | 0.1초 |
| postgres | 11.7초 | | SIGINT | 0.3초 |
| redis | 3.5초 | | SIGTERM | 0.3초 |
| httpd | 3.4초 | 200 | SIGWINCH | 1.1초 |
| prom/prometheus | 4.7초 | 200 | SIGTERM | 0.1초 |
| mysql | 34.5초 | | SIGTERM | 1.5초 |
| grafana/grafana | 45.5초 | 200 | SIGTERM | 0.3초 |

| 한 번 실행하는 이미지 | 확인한 것 |
|---|---|
| python | 스크립트 실행, `ssl`과 `sqlite3` 모듈 |
| hello-world | 셸이 없는 이미지 |
| ghcr.io/fluxcd/flux-cli:v2.3.0 | Docker Hub가 아닌 레지스트리, `User` 경고 |
| quay.io/prometheus/busybox | Docker Hub가 아닌 레지스트리 |
| postgres (비밀번호 없음) | 이미지의 안내 메시지와 종료 코드 1 |
| alpine `/no/such/binary` | 없는 명령의 에러와 종료 코드 1 |

elasticsearch 8.15.0은 실행되지 않는다. root 실행을 이미지가 스스로 거부한다. gocker가 `User`를 지원하지 않는 동안의 알려진 한계다([설계 결정](decisions.md) 22번).

## 4. 남은 실패

| 테스트 | 증상 | 원인 |
|---|---|---|
| C21 | `create -t`로 만든 컨테이너를 `start`할 수 없다 | 가상 터미널을 유지할 프로세스(데몬)가 없다. 받아들인 한계다([설계 결정](decisions.md) 16번) |
| R35 | `run -d -t`가 실패한다 | 위와 같다 |
| D24 | `exec -i`가 입력이 끝나도 종료되지 않는다 | Phase 1의 containerd 기반 구현이다. `runc exec`로 옮길 때 고친다 |

## 5. 관찰 항목

판정하지 않고 현재 동작만 기록한다.

| 테스트 | 현재 동작 |
|---|---|
| R36, P15 | `-ti`, `-aq`처럼 묶은 플래그는 지원하지 않는다 |
| T28 | `run -d`로 실행한 컨테이너의 종료 코드는 기록되지 않는다 |
| D33 | `exec`는 `gocker run`으로 만든 컨테이너에 쓸 수 없다 |

## 6. 다시 실행하기

```bash
go build -o gocker .
```

```bash
sudo bash scripts/e2e.sh
```

```bash
sudo bash scripts/fulltest.sh
```

```bash
sudo bash scripts/imagetest.sh
```

`fulltest.sh`는 호스트의 gocker 컨테이너를 모두 지우고 containerd를 잠시 멈추므로 테스트 전용 호스트에서 실행한다. 레지스트리의 `latest` 이미지를 쓰므로, 이미지가 갱신되면 결과가 달라질 수 있다.

## 7. 전체 명령 테스트 목록

### 전역

| ID | 테스트 | 결과 |
|---|---|---|
| G01 | 인자 없이 실행하면 사용법 출력 | 성공 |
| G02 | help | 성공 |
| G03 | -h | 성공 |
| G04 | --help | 성공 |
| G05 | 알 수 없는 명령어는 실패 | 성공 |
| G06 | create -h (도움말은 성공으로 끝나야 함) | 성공 |
| G07 | start -h | 성공 |
| G08 | run -h | 성공 |
| G09 | stop -h | 성공 |
| G10 | ps -h | 성공 |
| G11 | rm -h | 성공 |
| G12 | 정의되지 않은 플래그는 실패 | 성공 |

### create

| ID | 테스트 | 결과 |
|---|---|---|
| C01 | create alpine → 12자리 ID 출력 | 성공 |
| C02 | 생성 직후 상태는 CREATED, 기본 명령은 /bin/sh | 성공 |
| C03 | create: 이미지를 지정하지 않으면 실패 | 성공 |
| C04 | 이미지 이름과 기본 명령이 기록됨 | 성공 |
| C05 | create alpine:latest sleep 300 → 명령 기록 | 성공 |
| C06 | 지정한 명령이 기록됨 | 성공 |
| C07 | --name 지정 | 성공 |
| C08 | ps -a에 이름 표시 | 성공 |
| C09 | 같은 --name 으로 create 하면 거부 | 성공 |
| C10 | 거부된 create는 흔적을 남기지 않음 | 성공 |
| C11 | --hostname 지정 | 성공 |
| C12 | --hostname 이 컨테이너에 적용됨 (start 후 로그 확인) | 성공 |
| C13 | --rootfs 로 아카이브 지정 (인자는 모두 명령) | 성공 |
| C14 | --rootfs 사용 시 이미지/명령 기록 | 성공 |
| C15 | 아카이브를 이미지 자리에 쓰면 --rootfs 안내 | 성공 |
| C16 | 존재하지 않는 --rootfs 는 실패 | 성공 |
| C17 | 실패한 create는 롤백되어 흔적이 없음 | 성공 |
| C18 | 존재하지 않는 실행 파일은 실패 (runc create 단계) | 성공 |
| C19 | runc create 실패 후 롤백되어 흔적이 없음 | 성공 |
| C20 | create -t (거부하지 않음) | 성공 |
| C21 | create -t 컨테이너를 start 하면 RUNNING | **실패** |
| C22 | 존재하지 않는 이미지는 실패하고 흔적이 없음 | 성공 |
| C23 | 정의되지 않은 플래그는 실패 | 성공 |
| C24 | create -e, -w, --entrypoint 가 start 때 적용됨 | 성공 |
| C25 | config.json 은 root 만 읽을 수 있음 | 성공 |

### start

| ID | 테스트 | 결과 |
|---|---|---|
| S01 | start <ID> | 성공 |
| S02 | start 후 RUNNING, PID 기록, 프로세스 존재 | 성공 |
| S03 | start <이름> | 성공 |
| S04 | start <ID 접두어 6자> | 성공 |
| S05 | 3자 접두어는 인정하지 않음 | 성공 |
| S06 | 여러 컨테이너를 한 번에 start | 성공 |
| S07 | 이미 실행 중이면 실패 | 성공 |
| S08 | STOPPED 컨테이너는 다시 start 불가 | 성공 |
| S09 | 존재하지 않는 컨테이너는 실패 | 성공 |
| S10 | 인자 없으면 실패 | 성공 |
| S11 | 여러 개 중 하나가 없으면 그 지점에서 중단 | 성공 |
| S12 | 중단 전 대상은 시작됨, 이후 대상은 그대로 | 성공 |
| S13 | 곧바로 끝나는 명령: start 성공 후 STOPPED로 관측 | 성공 |
| S14 | create/start 컨테이너의 출력은 container.log 에 기록 | 성공 |

### run

| ID | 테스트 | 결과 |
|---|---|---|
| R01 | 포그라운드 run: 출력 전달 | 성공 |
| R02 | 종료 후 컨테이너가 STOPPED로 남고 종료 코드 0 기록 | 성공 |
| R03 | --rm: 출력 전달 | 성공 |
| R04 | --rm: 종료 후 흔적 없음 | 성공 |
| R05 | 종료 코드 전파 (exit 7) | 성공 |
| R06 | 종료 코드 전파 + 기록 (exit 3, --rm 없음) | 성공 |
| R07 | 종료 코드 3이 레코드에 기록됨 | 성공 |
| R08 | -d: ID 출력 후 즉시 반환 | 성공 |
| R09 | -d: 백그라운드에서 RUNNING | 성공 |
| R10 | -d --name | 성공 |
| R11 | -d --name: 이름으로 조회됨 | 성공 |
| R12 | -d --rm 은 거부 | 성공 |
| R13 | 거부된 run은 컨테이너를 만들지 않음 | 성공 |
| R14 | 같은 --name 으로 run 하면 거부 | 성공 |
| R15 | 이름 중복으로 거부된 run은 흔적 없음 | 성공 |
| R16 | -t: 가상 터미널로 실행 | 성공 |
| R17 | -t: 컨테이너 stdout이 TTY | 성공 |
| R18 | -t 없음: 컨테이너 stdout이 TTY가 아님 | 성공 |
| R19 | -t: 종료 코드 전파 (exit 9) | 성공 |
| R20 | -it: 표준 입력으로 셸 조작 (exit 4) | 성공 |
| R21 | -i -t 를 따로 지정 | 성공 |
| R22 | -i (TTY 없이 표준 입력 전달) | 성공 |
| R23 | --hostname 지정 | 성공 |
| R24 | 기본 호스트명은 gocker | 성공 |
| R25 | --rootfs 지정 (인자는 모두 명령) | 성공 |
| R26 | run: 이미지를 지정하지 않으면 실패 | 성공 |
| R27 | 존재하지 않는 실행 파일은 실패 | 성공 |
| R28 | 실패한 run (--rm 없음)도 롤백되어 흔적 없음 | 성공 |
| R29 | 이미지 뒤의 플래그는 컨테이너 명령의 인자 | 성공 |
| R30 | PID 네임스페이스: 컨테이너 명령이 PID 1 | 성공 |
| R31 | 독립 rootfs (Alpine) | 성공 |
| R32 | stderr 전달 | 성공 |
| R33 | 기본 환경 변수 PATH | 성공 |
| R34 | -d: 출력은 container.log 에 기록 | 성공 |
| R35 | -d -t: 백그라운드 TTY 컨테이너가 RUNNING | **실패** |
| R36 | [관찰] -ti (묶은 단축 플래그) | 관찰 |
| R37 | 포그라운드 run 중 SIGINT (--rm 없음) → 137로 종료 | 성공 |
| R41 | SIGINT 후 유예 시간(2초) 뒤 종료 | 성공 |
| R42 | SIGINT로 끝난 컨테이너: STOPPED, 종료 코드 137 기록, 프로세스 없음 | 성공 |
| R38 | 포그라운드 run --rm 중 SIGINT → 137로 종료, 컨테이너 정리됨 | 성공 |
| R43 | run --rm 중 SIGTERM → 컨테이너 핸들러 실행, 43으로 종료 | 성공 |
| R44 | 핸들러로 끝난 --rm 컨테이너도 정리됨 | 성공 |
| R45 | run -t 중 gocker 에 SIGTERM → 컨테이너에 SIGTERM 전달, 43으로 종료 | 성공 |
| R46 | -e: 환경 변수 전달 | 성공 |
| R47 | -e 여러 번: 나중 값이 우선, 기본 PATH 는 유지 | 성공 |
| R48 | -e KEY: 현재 셸의 값을 전달 | 성공 |
| R49 | -e: 이름이 빈 값은 거부 | 성공 |
| R50 | -w: 작업 디렉터리 | 성공 |
| R51 | -w: 상대 경로는 거부 | 성공 |
| R52 | --entrypoint: 인자는 Entrypoint 뒤에 붙음 | 성공 |
| R53 | --entrypoint 만 주면 기본 명령(/bin/sh)을 쓰지 않음 | 성공 |
| R54 | --entrypoint "" 에 명령도 없으면 거부 | 성공 |
| R39 | 포그라운드로 실행 중인 컨테이너를 다른 터미널에서 stop | 성공 |
| R40 | stop 당한 포그라운드 run 은 137 로 종료하고 종료 코드 기록 | 성공 |

### stop

| ID | 테스트 | 결과 |
|---|---|---|
| T01 | stop -t 1 (SIGTERM 무시 → SIGKILL) | 성공 |
| T02 | -t 1: 약 1초 뒤 SIGKILL 로 종료 | 성공 |
| T03 | stop 후 STOPPED 기록, runc 도 stopped, 프로세스 없음 | 성공 |
| T04 | stop -t=2 (등호 형식) | 성공 |
| T05 | -t=2: 약 2초 뒤 종료 | 성공 |
| T06 | SIGTERM 을 처리하는 컨테이너는 곧바로 종료 | 성공 |
| T07 | 정상 종료는 타임아웃을 기다리지 않음 | 성공 |
| T08 | stop (기본 타임아웃 10초) | 성공 |
| T09 | 기본 타임아웃: 약 10초 뒤 SIGKILL | 성공 |
| T10 | 여러 컨테이너를 한 번에 stop | 성공 |
| T11 | stop <이름> | 성공 |
| T12 | stop <ID 접두어 6자> | 성공 |
| T13 | 이미 STOPPED 인 컨테이너 stop 은 성공 (멱등) | 성공 |
| T14 | CREATED (시작 전) 컨테이너 stop | 성공 |
| T15 | 스스로 종료한 컨테이너 stop → STOPPED 기록 | 성공 |
| T16 | 스스로 종료한 컨테이너는 대기 없이 반환 | 성공 |
| T17 | 존재하지 않는 컨테이너는 실패 | 성공 |
| T18 | 인자 없으면 실패 | 성공 |
| T19 | -t 0 은 거부 | 성공 |
| T20 | -t -1 은 거부 | 성공 |
| T21 | -t abc 는 거부 | 성공 |
| T22 | 거부된 stop 은 컨테이너를 건드리지 않음 | 성공 |
| T23 | 여러 개 중 하나가 없으면 그 지점에서 중단 | 성공 |
| T24 | 중단 전 대상은 중지됨, 이후 대상은 그대로 | 성공 |
| T25 | stop 대기 중 SIGINT → 곧바로 실패로 반환 | 성공 |
| T26 | SIGINT 후 30초를 기다리지 않음 | 성공 |
| T27 | 취소된 stop 은 STOPPED 로 기록하지 않음 | 성공 |
| T28 | [관찰] detach 컨테이너의 종료 코드 기록 | 관찰 |

### ps

| ID | 테스트 | 결과 |
|---|---|---|
| P01 | 컨테이너가 없을 때 ps -a 는 헤더만 출력 | 성공 |
| P02 | 컨테이너가 없을 때 ps -q 는 빈 출력 | 성공 |
| P03 | ps: 실행 중인 컨테이너만 | 성공 |
| P04 | ps -a: 모든 상태 | 성공 |
| P05 | ps --all | 성공 |
| P06 | 헤더 열 구성 | 성공 |
| P07 | PID 열: 실행 중이면 숫자, 아니면 - | 성공 |
| P08 | ps -q: 실행 중인 ID만 | 성공 |
| P09 | ps -a -q: 모든 ID | 성공 |
| P10 | ps -q -a (순서 무관) | 성공 |
| P11 | ps --all -q | 성공 |
| P12 | 추가 인자는 거부 | 성공 |
| P13 | CREATED 열 표시 (N seconds ago) | 성공 |
| P14 | 긴 명령은 30자로 잘려 ... 로 표시 | 성공 |
| P15 | [관찰] ps -aq (묶은 단축 플래그) | 관찰 |

### rm

| ID | 테스트 | 결과 |
|---|---|---|
| M01 | STOPPED 컨테이너 rm | 성공 |
| M02 | rm 후 레코드/잠금/번들/runc 컨테이너 없음 | 성공 |
| M03 | CREATED 컨테이너 rm | 성공 |
| M04 | RUNNING 컨테이너는 -f 없이 rm 불가 | 성공 |
| M05 | 거부된 rm 은 컨테이너를 건드리지 않음 | 성공 |
| M06 | rm -f: 실행 중인 컨테이너 강제 삭제 | 성공 |
| M07 | rm -f 후 흔적 없음, 프로세스도 종료됨 | 성공 |
| M08 | rm --force | 성공 |
| M09 | 여러 컨테이너를 한 번에 rm | 성공 |
| M10 | rm <이름> | 성공 |
| M11 | 삭제한 이름은 다시 사용할 수 있음 | 성공 |
| M12 | rm <ID 접두어 6자> | 성공 |
| M13 | 존재하지 않는 컨테이너는 실패 | 성공 |
| M14 | 인자 없으면 실패 | 성공 |
| M15 | 여러 개 중 하나가 없으면 그 지점에서 중단 | 성공 |
| M16 | 중단 전 대상은 삭제됨, 이후 대상은 그대로 | 성공 |
| M17 | rm -f 로 STOPPED 컨테이너 삭제 | 성공 |
| M18 | 유령 RUNNING: ps -a 에 STOPPED 로 표시, ps 에는 없음 | 성공 |
| M19 | 유령 RUNNING: -f 없이 rm 가능 | 성공 |
| M20 | 모두 삭제한 뒤 저장소/번들/runc 에 남은 것 없음 | 성공 |

### 이미지

| ID | 테스트 | 결과 |
|---|---|---|
| D02 | pull docker.io/library/alpine:latest | 성공 |
| D03 | pull alpine:latest (짧은 이름) | 성공 |
| D04 | pull --platform=linux/amd64 | 성공 |
| D05 | pull 다른 레지스트리 (quay.io) | 성공 |
| D06 | pull --platform=linux/arm64 | 성공 |
| D07 | pull: 이미지 미지정은 실패 | 성공 |
| D08 | pull: 이미지 두 개는 실패 | 성공 |
| D09 | pull: 존재하지 않는 이미지는 실패 | 성공 |
| D10 | pull -h | 성공 |
| D11 | images | 성공 |
| D12 | images --name library/busybox (필터) | 성공 |
| D13 | images --platform=linux/amd64 | 성공 |
| D14 | images: 호스트와 다른 플랫폼은 불일치로 표시 | 성공 |
| D15 | images: 추가 인자는 실패 | 성공 |
| D16 | images -h | 성공 |
| D17 | rmi 이름으로 삭제 | 성공 |
| D18 | rmi 이미지 ID로 삭제 | 성공 |
| D19 | rmi: 없는 이미지는 실패 | 성공 |
| D34 | rmi: 이미지 미지정은 실패 | 성공 |
| D35 | rmi -h | 성공 |
| D36 | pull --ns, --snapshotter 는 없는 플래그 | 성공 |

### containerd

| ID | 테스트 | 결과 |
|---|---|---|
| D01 | version | 성공 |
| D20 | (준비) ctr 로 containerd 컨테이너 gk-exec 실행 | 성공 |
| D21 | exec: 명령 실행 | 성공 |
| D22 | exec: 종료 코드 전파 (exit 5) | 성공 |
| D23 | exec -t | 성공 |
| D24 | exec -i | **실패** |
| D25 | exec -it | 성공 |
| D26 | exec -d (백그라운드 실행) | 성공 |
| D27 | exec: 존재하지 않는 컨테이너는 실패 | 성공 |
| D28 | (준비) ctr 로 gocker-test 네임스페이스에 gk-exec2 실행 | 성공 |
| D29 | exec --ns gocker-test | 성공 |
| D30 | exec: 인자 없으면 실패 | 성공 |
| D31 | exec: 명령 없이 컨테이너만 주면 실패 | 성공 |
| D32 | exec -h | 성공 |
| D33 | [관찰] gocker run 으로 만든 컨테이너에 exec | 관찰 |

### 독립성

| ID | 테스트 | 결과 |
|---|---|---|
| X01 | (준비) containerd 중지됨 | 성공 |
| X02 | containerd 없이 run --rm | 성공 |
| X03 | containerd 없이 create → start → ps → stop → rm | 성공 |
| X04 | containerd 없이 version (gocker 버전은 출력) | 성공 |
| X05 | containerd 없이 rmi → pull → images | 성공 |
