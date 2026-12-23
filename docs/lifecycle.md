# Gocker Phase 2 상태 모델과 라이프사이클

- 기준: `phase2_clean` 브랜치, 커밋 `e8bf747` (2026-11-17)
- 이후 변경: 백그라운드 컨테이너의 종료 기록은 `phase2_daemon` 브랜치 기준이다 (2026-12-22)
- 관련 문서: [아키텍처](architecture.md), [설계 결정 기록](decisions.md), [운영 정책](policies.md)

## 1. 상태

| 상태 | 뜻 | 저장 여부 |
|---|---|---|
| `CREATED` | 번들과 runc 컨테이너가 만들어졌고 사용자 명령은 아직 실행되지 않았다 | 저장 |
| `RUNNING` | 컨테이너 프로세스가 실행 중이다 | 저장 |
| `STOPPED` | 컨테이너 프로세스가 끝났다. 번들과 레코드는 남아 있다 | 저장 |
| `DELETED` | 삭제되었다 | 저장하지 않음. 레코드가 없는 것으로 표현한다 |

```mermaid
stateDiagram-v2
    [*] --> CREATED: create, run
    CREATED --> RUNNING: start
    RUNNING --> STOPPED: stop, 프로세스 종료
    CREATED --> STOPPED: stop (시작 전)
    CREATED --> [*]: rm
    STOPPED --> [*]: rm
    RUNNING --> [*]: rm -f
```

- `STOPPED`에서 나가는 전이는 삭제뿐이다. **중지된 컨테이너는 다시 시작할 수 없다.**
- 같은 상태로의 전환은 허용한다. `stop`을 두 번 호출해도 성공한다.
- 규칙은 [store/state.go](../pkg/store/state.go)의 `allowedTransitions`에 있다.

## 2. 저장된 상태와 관측한 상태

컨테이너의 상태를 말해 주는 곳이 둘이다.

| | 저장된 상태 | 관측한 상태 |
|---|---|---|
| 출처 | `/var/lib/gocker/state/<id>.json` | `runc state <id>` |
| 뜻 | gocker 명령이 마지막으로 기록한 것 | 지금 실제로 프로세스가 어떤지 |
| 바꾸는 방법 | `TransitionTo` (상태 머신 규칙을 검사) | `ApplyObserved` (규칙을 검사하지 않음) |

보통은 둘이 같다. 컨테이너가 끝나면 부모 프로세스(포그라운드 `run` 또는 shim)가 곧바로 레코드를 고친다. 그 프로세스가 기록하기 전에 죽으면(강제 종료, 정전 등) 고쳐 줄 프로세스가 없어 둘이 어긋난다.

**실행 중인지에 대해서는 runc가 기준이다.** 조회할 때마다 저장된 레코드를 읽고 그 위에 runc 관측을 덮어 보여 준다.

| runc가 말하는 것 | 저장된 상태 | 사용자에게 보이는 상태 |
|---|---|---|
| `running` | 무엇이든 | `RUNNING` (PID는 runc가 알려 준 값) |
| `stopped` | 무엇이든 | `STOPPED` |
| `created`, `creating` | 무엇이든 | 저장된 상태 그대로 |
| 그런 컨테이너 없음 | `RUNNING` | `STOPPED` (유령 RUNNING, 4장 참고) |
| 그런 컨테이너 없음 | `CREATED`, `STOPPED` | 저장된 상태 그대로 |
| 조회 실패 (그 밖의 이유) | 무엇이든 | 저장된 상태 그대로 |

**조회는 레코드를 고치지 않는다.** `ps`와 내부 조회(`get`)는 관측 결과를 반환값에만 반영한다. 레코드를 쓰는 것은 상태를 바꾸는 명령과, 컨테이너의 종료를 수거한 부모 프로세스뿐이다.

## 3. 누가 레코드를 쓰는가

| 시점 | 레코드에 쓰는 내용 |
|---|---|
| `create`, `run`의 시작 | 새 레코드 (`CREATED`). 번들과 runc 컨테이너보다 먼저 쓴다 |
| `start` 성공 | `RUNNING`, PID, `startedAt` |
| `stop`이 종료를 확인 | `STOPPED` |
| 포그라운드 `run`이 종료 상태를 수거 | `STOPPED`, `exitCode`, `finishedAt` |
| shim이 종료 상태를 수거 (`run -d`, `create`로 만든 컨테이너) | 위와 같음. 남은 출력을 로그에 모두 기록한 뒤에 쓴다 |
| `--rm`으로 만든 컨테이너가 끝남 | 위와 같이 쓴 뒤, 맡은 프로세스(포그라운드 `run` 또는 shim)가 레코드까지 삭제 |
| `rm` | 레코드 삭제 (가장 마지막에) |
| `ps` | 쓰지 않음 |

이 표에서 따라 나오는 동작이 있다.

- `run -d`로 띄운 컨테이너가 스스로 끝나면 shim이 `STOPPED`와 종료 코드를 기록한다. gocker 명령을 실행하지 않아도 레코드가 맞는다.
- `stop`이 기록하는 `STOPPED`에는 종료 코드가 없다. 종료 코드는 부모 프로세스가 이어서 채운다. `stop`은 shim이 기록을 마칠 때까지 기다린 뒤 반환한다.
- `run -d`와 `create`로 만든 컨테이너는 종료 코드가 보이는 순간 로그도 완성되어 있다.
- `--rm`으로 만든 컨테이너를 `stop`하면, `stop`이 반환했을 때 이미 삭제되어 있다.
- shim이 강제로 죽은 뒤에 컨테이너가 끝나면 **레코드는 `RUNNING`인 채로 남는다.** `ps -a`는 runc 관측에 따라 `STOPPED`로 보여 준다. 그 컨테이너에 `stop`을 호출하면 신호를 보내지 않고 레코드만 `STOPPED`로 맞춘다.
- `rm`은 관측한 상태로 판단하므로, 레코드가 `RUNNING`이어도 실제로 끝났으면 `-f` 없이 지울 수 있다.

## 4. 유령 RUNNING

시스템이 정상적으로 종료될 때는 shim이 SIGTERM을 받아 컨테이너를 끝내고 `STOPPED`를 기록한다. 정전처럼 그럴 틈이 없었거나 shim이 먼저 강제로 죽었으면, 재부팅한 뒤 runc의 상태 디렉터리(`/run/runc`, tmpfs)는 비어 있고 프로세스도 없는데 레코드만 `RUNNING`으로 남는다.

- 레코드가 `RUNNING`이고 runc가 그 컨테이너를 모르면 `STOPPED`로 보여 준다.
- 레코드는 고치지 않는다. `stop`이나 `rm`을 호출하면 그때 정리된다.
- `CREATED`에는 적용하지 않는다. 생성 도중에는 레코드가 runc 컨테이너보다 먼저 만들어지므로 "runc가 모른다"가 정상이기 때문이다.

구현은 [runtime.go](../pkg/runtime/runtime.go)의 `observe`에 있다.

## 5. 명령별 동작

"상태"는 관측을 반영한 상태다.

| 명령 | `CREATED` | `RUNNING` | `STOPPED` |
|---|---|---|---|
| `start` | 시작한다 | 실패 (이미 실행 중) | 실패 (다시 시작할 수 없음) |
| `stop` | 중지하고 `STOPPED` 기록 | 종료 신호(기본 SIGTERM), 필요하면 SIGKILL 후 `STOPPED` 기록 | 성공 (신호를 보내지 않음) |
| `attach` | 실패 (먼저 `start`) | 붙는다. 상태는 바뀌지 않는다 | 실패 (출력은 `logs`로 본다) |
| `rm` | 삭제한다 | 실패. `-f`를 주면 강제 삭제 | 삭제한다 |
| `ps` | `-a`일 때 표시 | 표시 | `-a`일 때 표시 |

`stop`은 저장된 상태가 아니라 runc 관측만 보고 판단한다. 레코드는 `STOPPED`인데 실제로는 살아 있는 컨테이너도 중지된다.

## 6. 만드는 순서와 지우는 순서

| | 순서 | 이유 |
|---|---|---|
| 생성 | 레코드 → 번들 → runc 컨테이너 | 도중에 gocker가 죽어도 컨테이너가 `ps -a`에 보이고 `rm`으로 지울 수 있다 |
| 생성 실패 시 롤백 | runc 컨테이너 → 번들 → 레코드 | 생성의 역순 |
| 삭제 | runc 컨테이너 → 번들 → 레코드 | 도중에 실패해도 레코드가 남아 다시 `rm`할 수 있다 |

원칙은 하나다. **컨테이너가 존재한다는 것은 레코드가 있다는 것이다.** 번들과 runc 컨테이너는 레코드에 딸린 리소스다. 레코드는 항상 가장 먼저 생기고 가장 나중에 사라진다.

롤백과 삭제는 도중에 실패하면 거기서 멈춘다. 자세한 규칙은 [운영 정책](policies.md)에 있다.

## 7. 종료 코드

종료 상태는 커널이 부모 프로세스에게만 넘겨준다. `runc create`는 컨테이너 프로세스를 만든 뒤 곧바로 끝나므로, 컨테이너 프로세스는 고아가 되어 호스트의 PID 1에 입양되고 종료 코드는 거기서 버려진다.

그래서 컨테이너를 끝까지 맡을 프로세스가 `runc create` 전에 스스로 child subreaper가 된다. 그러면 고아가 된 컨테이너 프로세스가 그 프로세스에 입양되고, 직접 `wait4`로 종료 상태를 수거할 수 있다. 포그라운드 `run`은 gocker 자신이, `run -d`와 `create`는 shim이 이 역할을 한다.

| 실행 방식 | 종료 코드 | 레코드의 `exitCode` |
|---|---|---|
| 포그라운드 `run`, 정상 종료 | 컨테이너의 종료 코드 | 기록 |
| 포그라운드 `run`, 시그널로 종료 | 128 + 시그널 번호 (SIGKILL이면 137) | 기록 |
| 포그라운드 `run`을 다른 터미널에서 `stop` | 위 두 규칙과 같다 | 기록 |
| `run -d`, `create` + `start` | 위 두 규칙과 같다 (`run -d` 자체는 0으로 끝난다) | shim이 기록 |
| 부모 프로세스가 기록하기 전에 죽은 컨테이너 (강제 종료, 정전 등) | 알 수 없다 | 없음 |
| 시작하지 않고 `stop`한 컨테이너 | 없다. 사용자의 명령이 실행된 적이 없다 | 없음 |

## 8. 컨테이너 레코드

```json
{
  "id": "3f9a1c0b7e2d",
  "name": "web",
  "createdAt": "2026-11-17T01:23:45.678Z",
  "image": "docker.io/library/alpine:latest",
  "command": ["sh", "-c", "exit 3"],
  "bundlePath": "/var/lib/gocker/containers/3f9a1c0b7e2d",
  "state": "STOPPED",
  "pid": 0,
  "startedAt": "2026-11-17T01:23:45.912Z",
  "finishedAt": "2026-11-17T01:23:45.987Z",
  "exitCode": 3
}
```

- `name`, `terminal`(`-t`로 만들었는지), `startedAt`, `finishedAt`, `exitCode`, `stopSignal`(이미지가 지정한 종료 신호), `autoRemove`(`--rm`으로 만들었는지)는 값이 없으면 필드 자체가 없다.
- `finishedAt`과 `exitCode`는 종료를 직접 수거한 프로세스가 함께 남긴다. 하나만 있는 경우는 없다.
- `command`는 이미지의 Entrypoint까지 합친 전체 명령이다.
- `image`는 이미지의 전체 이름이다. `--rootfs`로 만들었으면 아카이브의 경로다.
- `pid`는 `RUNNING`일 때만 0이 아니다.
- 레코드는 임시 파일에 쓰고 fsync한 뒤 rename한다. 쓰는 도중 중단돼도 기존 레코드가 깨지지 않는다.

## 9. 컨테이너 참조

`start`, `stop`, `logs`, `attach`, `rm`은 ID 대신 이름이나 ID의 앞부분을 받을 수 있다.

| 순서 | 일치 조건 |
|---|---|
| 1 | 전체 ID (12자리) |
| 2 | 이름이 정확히 같거나, ID가 그 문자열로 시작 (4자 이상일 때만) |

- 2번에서 후보가 둘 이상이면 고르지 않고 에러를 반환한다.
- 이름은 컨테이너 사이에서 유일하다. 삭제하면 그 이름을 다시 쓸 수 있다.
- 해석은 저장된 레코드만 보고 한다. runc를 조회하지 않는다.

## 10. 시나리오로 보는 상태 변화

**포그라운드 실행**

| 순간 | 레코드 | runc | 보이는 상태 |
|---|---|---|---|
| `run` 시작 | `CREATED` | 없음 → `created` | `CREATED` |
| `runc start` 뒤 | `RUNNING` | `running` | `RUNNING` |
| 프로세스 종료, gocker가 수거 | `STOPPED`, `exitCode` | `stopped` | `STOPPED` |

**백그라운드 실행 후 스스로 종료**

| 순간 | 레코드 | runc | 보이는 상태 |
|---|---|---|---|
| `run -d` 반환 | `RUNNING` | `running` | `RUNNING` |
| 프로세스 종료 (gocker 없음) | `RUNNING` | `stopped` | `STOPPED` |
| 곧바로 shim이 수거 | `STOPPED`, `exitCode` | `stopped` | `STOPPED` |

**shim이 강제로 죽은 뒤 스스로 종료**

| 순간 | 레코드 | runc | 보이는 상태 |
|---|---|---|---|
| shim이 죽음 (컨테이너는 계속 실행) | `RUNNING` | `running` | `RUNNING` |
| 프로세스 종료 | `RUNNING` | `stopped` | `STOPPED` |
| `stop` 호출 | `STOPPED` (`exitCode` 없음) | `stopped` | `STOPPED` |

shim이 죽으면 컨테이너의 출력을 받을 곳도 없어진다. 출력이 실패했을 때 끝나는 프로그램이나, `-t`로 만들어 터미널에서 입력을 읽는 셸은 곧 끝나서 두 번째 줄로 넘어간다.

**실행 중 전원이 갑자기 꺼짐**

| 순간 | 레코드 | runc | 보이는 상태 |
|---|---|---|---|
| 꺼지기 전 | `RUNNING` | `running` | `RUNNING` |
| 다시 켠 뒤 | `RUNNING` | 없음 | `STOPPED` |
| `rm` 호출 | 삭제 | 없음 | 없음 |
