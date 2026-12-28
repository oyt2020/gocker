#!/usr/bin/env bash
# Gocker 런타임 라이프사이클 E2E 테스트 (root 권한 필요)
# 실패해도 중단하지 않고 끝까지 실행한 뒤, 실패한 명령어 목록만 모아서 출력한다. (set -e 사용 안 함)
set -u
. "$(dirname "$0")/isolate.sh" || exit 1   # 호스트에 있던 컨테이너와 분리한다

GOCKER="${GOCKER:-./gocker}"
# 테스트에 쓸 alpine 이미지. 익명 다운로드 횟수 제한이 엄격한 Docker Hub 대신 AWS의 공개 미러를 쓴다.
ALPINE="${E2E_ALPINE:-public.ecr.aws/docker/library/alpine:latest}"
ARCHIVE=assets/alpine-minirootfs.tar.gz
TMP=$(mktemp -d)
FAILED=()
LAST_OUT=""
n=0

# run_case <설명> <명령...> : 성공(exit 0)을 기대한다.
# 출력은 파이프가 아닌 파일로 받는다 (run -d 컨테이너가 gocker의 stdout을 물고 있어도 멈추지 않도록).
run_case() {
  local desc="$1"; shift
  n=$((n + 1))
  local log="$TMP/$n.log"
  timeout 60 "$@" >"$log" 2>&1
  local rc=$?
  if [ $rc -eq 0 ]; then
    echo "PASS  $desc"
  else
    echo "FAIL  $desc (exit=$rc)"
    echo "::group::$desc 출력"; cat "$log"; echo "::endgroup::"
    FAILED+=("$desc  ->  $*")
  fi
  LAST_OUT=$(tail -n 1 "$log" | tr -d '\r')
}

# expect_contains <설명> <기대 문자열> <명령...> : 성공 + 출력에 기대 문자열 포함
expect_contains() {
  local desc="$1" want="$2"; shift 2
  run_case "$desc" "$@"
  if [ -z "$want" ] || ! grep -q -- "$want" "$TMP/$n.log"; then
    echo "FAIL  $desc (출력에 '$want' 없음)"
    FAILED+=("$desc  ->  출력에 '$want' 없음")
  fi
}

# expect_exit <설명> <기대 종료 코드> <명령...> : 명령이 정확히 그 종료 코드로 끝나야 한다
expect_exit() {
  local desc="$1" want="$2"; shift 2
  n=$((n + 1))
  local log="$TMP/$n.log"
  timeout 60 "$@" >"$log" 2>&1
  local rc=$?
  if [ $rc -eq "$want" ]; then
    echo "PASS  $desc"
  else
    echo "FAIL  $desc (exit=$rc, 기대=$want)"
    echo "::group::$desc 출력"; cat "$log"; echo "::endgroup::"
    FAILED+=("$desc  ->  $* (exit=$rc, 기대=$want)")
  fi
}

# expect_eq <설명> <기대 값> <실제 값>
expect_eq() {
  n=$((n + 1))
  if [ "$2" = "$3" ]; then
    echo "PASS  $1"
  else
    echo "FAIL  $1 (결과='$3', 기대='$2')"
    FAILED+=("$1  ->  결과='$3', 기대='$2'")
  fi
}

# exit_of <ID 또는 이름> : ps -a의 EXIT CODE 열
exit_of() { $GOCKER ps -a | awk -v c="$1" '$1==c || $2==c {print $5}'; }
# wait_exit <ID 또는 이름> : 종료 코드가 기록될 때까지 최대 5초 기다린다
wait_exit() {
  for _ in $(seq 1 50); do
    [ "$(exit_of "$1")" != - ] && return
    sleep 0.1
  done
}

# --- 0. 이미지: 로컬에 없으면 run이 자동으로 받는다 ---
$GOCKER rmi "$ALPINE" >/dev/null 2>&1
expect_contains "없는 이미지는 run이 자동으로 다운로드" "^auto-pulled$" $GOCKER run --rm $ALPINE echo auto-pulled
expect_contains "이미지의 기본 명령(Cmd) 기록" "/bin/sh" sh -c "id=\$($GOCKER create $ALPINE) && $GOCKER ps -a | grep \$id && $GOCKER rm \$id"
expect_contains "로컬 아카이브 실행 (--rootfs)" "^from-archive$" $GOCKER run --rm --rootfs $ARCHIVE echo from-archive
expect_exit "이미지 없이 run하면 거부" 1 $GOCKER run --rm
expect_exit "아카이브를 이미지 자리에 쓰면 거부" 1 $GOCKER run --rm $ARCHIVE echo hi

# --- 1. create → start → stop → rm ---
run_case "create" $GOCKER create $ALPINE sleep 300
CID=$LAST_OUT
expect_contains "create 후 ps -a에 존재" "$CID" $GOCKER ps -a -q
run_case "start" $GOCKER start "$CID"
expect_contains "start 후 ps에 존재(running)" "$CID" $GOCKER ps -q
run_case "stop" $GOCKER stop -t 2 "$CID"
run_case "rm" $GOCKER rm "$CID"

# --- 2. run -d (백그라운드) → stop → rm ---
run_case "run -d" $GOCKER run -d $ALPINE sleep 300
DID=$LAST_OUT
expect_contains "run -d 후 ps에 존재(running)" "$DID" $GOCKER ps -q
run_case "run -d 후 stop" $GOCKER stop -t 2 "$DID"
run_case "run -d 후 rm" $GOCKER rm "$DID"

# --- 3. run (포그라운드) --rm ---
expect_contains "run 포그라운드 --rm" "hello" $GOCKER run --rm $ALPINE echo hello

# --- 3-1. rootfs 해제: 아카이브에 적힌 권한과 소유자가 컨테이너 안에서 그대로 보인다 ---
expect_contains "rootfs 특수 권한 보존 (/tmp 1777)" "^1777$" $GOCKER run --rm $ALPINE stat -c %a /tmp
expect_contains "rootfs 소유자 보존 (/etc/shadow 0:42)" "^0:42$" $GOCKER run --rm $ALPINE stat -c %u:%g /etc/shadow

# --- 3-2. 프로세스 설정: 환경 변수, 작업 디렉터리, Entrypoint ---
expect_contains "run -e" "^hi there$" $GOCKER run --rm -e GREETING="hi there" $ALPINE sh -c 'echo "$GREETING"'
expect_contains "run -w (없는 디렉터리는 만들어진다)" "^/srv/app$" $GOCKER run --rm -w /srv/app $ALPINE pwd
expect_contains "run --entrypoint" "^from-entrypoint$" $GOCKER run --rm --entrypoint /bin/echo $ALPINE from-entrypoint
expect_exit "run -w 상대 경로 거부" 1 $GOCKER run --rm -w relative $ALPINE pwd

# --- 4. run -t (포그라운드 + 가상 터미널) --rm ---
# CI에는 실제 TTY가 없으므로 script(1)로 PTY를 붙여 터미널 경로를 검증한다
expect_contains "run -t 포그라운드 --rm" "tty-ok" script -qec "$GOCKER run -t --rm $ALPINE echo tty-ok" /dev/null

# --- 5. 포그라운드 run 종료 코드 전파 (subreaper + wait) ---
expect_exit "run 종료 코드 전파" 7 $GOCKER run --rm $ALPINE sh -c 'exit 7'
expect_exit "run -t 종료 코드 전파" 9 script -qec "$GOCKER run -t --rm $ALPINE sh -c 'exit 9'" /dev/null

# 시그널로 죽은 컨테이너는 128+시그널 번호. 포그라운드 run을 백그라운드 잡으로 띄우고 밖에서 stop한다.
# sleep은 컨테이너의 PID 1이라 SIGTERM을 무시하므로 타임아웃 뒤 SIGKILL(9)로 종료된다 → 137
$GOCKER run --name e2e-sig $ALPINE sleep 300 >"$TMP/sig.log" 2>&1 &
SIG_JOB=$!
for _ in $(seq 1 50); do
  $GOCKER ps | grep -q e2e-sig && break
  sleep 0.1
done
run_case "포그라운드 컨테이너 stop" $GOCKER stop -t 1 e2e-sig
expect_eq "포그라운드 컨테이너도 stop이 반환하면 종료 코드가 기록되어 있음" 137 "$(exit_of e2e-sig)"
wait $SIG_JOB
SIG_RC=$?
n=$((n + 1))
if [ $SIG_RC -eq 137 ]; then
  echo "PASS  run 시그널 종료 코드 (SIGKILL=137)"
else
  echo "FAIL  run 시그널 종료 코드 (exit=$SIG_RC, 기대=137)"
  echo "::group::run 출력"; cat "$TMP/sig.log"; echo "::endgroup::"
  FAILED+=("run 시그널 종료 코드  ->  exit=$SIG_RC, 기대=137")
fi
run_case "포그라운드 컨테이너 rm" $GOCKER rm e2e-sig

# 포그라운드 --rm 컨테이너를 밖에서 stop: run이 컨테이너를 지운 뒤에 stop이 반환한다. 그래서 같은 이름을 곧바로 다시 쓸 수 있다.
$GOCKER run --rm --name e2e-fgrm $ALPINE sleep 300 >"$TMP/fgrm.log" 2>&1 &
FGRM_JOB=$!
for _ in $(seq 1 50); do
  $GOCKER ps | grep -q e2e-fgrm && break
  sleep 0.1
done
run_case "포그라운드 --rm 컨테이너 stop" $GOCKER stop -t 1 e2e-fgrm
run_case "stop이 반환하면 이미 삭제되어 같은 이름을 다시 쓸 수 있음" $GOCKER create --name e2e-fgrm $ALPINE true
run_case "다시 만든 컨테이너 rm" $GOCKER rm e2e-fgrm
wait $FGRM_JOB
expect_eq "stop으로 끝난 run --rm의 종료 코드" 137 "$?"

# --- 6. 이미 스스로 종료한 컨테이너 stop (신호 없이 성공해야 한다) → rm ---
run_case "run -d (즉시 종료)" $GOCKER run -d $ALPINE true
XID=$LAST_OUT
sleep 1
run_case "종료된 컨테이너 stop" $GOCKER stop -t 2 "$XID"
run_case "종료된 컨테이너 rm" $GOCKER rm "$XID"

# --- 7. stop 도중 Ctrl+C(SIGINT): 곧바로 실패로 반환하고, 살아 있는 컨테이너를 STOPPED로 기록하지 않는다 ---
run_case "run -d (SIGTERM 무시)" $GOCKER run -d $ALPINE sleep 300
IID=$LAST_OUT
# sleep은 PID 1이라 SIGTERM을 무시하므로 stop은 30초 대기에 들어간다. 1초 뒤 SIGINT를 보내 중단시킨다.
INT_T0=$SECONDS
timeout -s INT 1 $GOCKER stop -t 30 "$IID" >"$TMP/int.log" 2>&1
INT_RC=$?
INT_ELAPSED=$((SECONDS - INT_T0))
n=$((n + 1))
if [ $INT_RC -ne 0 ] && [ $INT_ELAPSED -lt 10 ]; then
  echo "PASS  stop 도중 SIGINT → 곧바로 실패로 반환 (${INT_ELAPSED}s)"
else
  echo "FAIL  stop 도중 SIGINT (exit=$INT_RC, ${INT_ELAPSED}s)"
  echo "::group::stop 출력"; cat "$TMP/int.log"; echo "::endgroup::"
  FAILED+=("stop 도중 SIGINT  ->  exit=$INT_RC, ${INT_ELAPSED}s")
fi
expect_contains "취소된 stop 후에도 running" "$IID" $GOCKER ps -q
run_case "취소된 stop 후 rm -f" $GOCKER rm -f "$IID"

# --- 8. run -d --rm: 컨테이너가 끝나면 shim이 지운다 ---
run_case "run -d --rm" $GOCKER run -d --rm --name e2e-autorm $ALPINE sleep 1
expect_contains "run -d --rm 컨테이너가 running" "e2e-autorm" $GOCKER ps
for _ in $(seq 1 50); do [ -z "$($GOCKER ps -a -q)" ] && break; sleep 0.1; done
expect_eq "컨테이너가 끝나면 자동으로 삭제됨" "" "$($GOCKER ps -a -q)"
run_case "같은 이름으로 다시 run -d --rm" $GOCKER run -d --rm --name e2e-autorm $ALPINE sleep 300
run_case "run -d --rm 컨테이너 stop" $GOCKER stop -t 1 e2e-autorm
expect_eq "stop이 반환하면 이미 삭제되어 있음" "" "$($GOCKER ps -a -q)"

# --- 9. 이름은 유일해야 한다: 중복 생성 거부, 삭제 후 재사용 ---
run_case "create --name" $GOCKER create --name e2e-dup $ALPINE sleep 300
expect_exit "같은 이름으로 create 거부" 1 $GOCKER create --name e2e-dup $ALPINE sleep 300
expect_exit "같은 이름으로 run 거부" 1 $GOCKER run -d --name e2e-dup $ALPINE sleep 300
n=$((n + 1))
DUP_COUNT=$($GOCKER ps -a -q | wc -l)
if [ "$DUP_COUNT" -eq 1 ]; then
  echo "PASS  거부된 생성은 컨테이너를 남기지 않음"
else
  echo "FAIL  이름 중복 거부 후 컨테이너 수=$DUP_COUNT (기대=1)"
  FAILED+=("이름 중복 거부 후 컨테이너 수=$DUP_COUNT")
fi
run_case "이름으로 rm" $GOCKER rm e2e-dup
run_case "삭제 후 같은 이름 재사용" $GOCKER create --name e2e-dup $ALPINE sleep 300
run_case "재사용한 컨테이너 rm" $GOCKER rm e2e-dup

# --- 10. 포그라운드 run 중 gocker가 시그널을 받으면: 컨테이너를 끝내고(SIGTERM → 대기 → SIGKILL) 그 종료 코드로 종료 ---
# fg_signal <설명> <컨테이너 이름> <시그널> <기대 종료 코드> <출력에 있어야 할 문자열 또는 ''> <gocker run 인자...>
fg_signal() {
  local desc="$1" name="$2" sig="$3" want="$4" pat="$5"; shift 5
  n=$((n + 1))
  local log="$TMP/$n.log"
  $GOCKER run --name "$name" "$@" >"$log" 2>&1 </dev/null &
  local job=$!
  for _ in $(seq 1 50); do
    $GOCKER ps | grep -q "$name" && break
    sleep 0.1
  done
  sleep 0.3 # 컨테이너 안의 셸이 trap을 설치할 시간
  kill -"$sig" "$job"
  wait "$job"
  local rc=$?
  if [ $rc -eq "$want" ] && { [ -z "$pat" ] || grep -q -- "$pat" "$log"; }; then
    echo "PASS  $desc"
  else
    echo "FAIL  $desc (exit=$rc, 기대=$want${pat:+, 출력에 '$pat' 필요})"
    echo "::group::$desc 출력"; cat "$log"; echo "::endgroup::"
    FAILED+=("$desc  ->  exit=$rc, 기대=$want")
  fi
}
# SIGTERM / SIGINT 를 받으면 표시를 남기고 종료 코드 7로 끝나는 컨테이너 (정상 정리를 흉내)
TRAP_SH='trap "echo TRAP-HANDLED; exit 7" TERM INT; while :; do sleep 0.2; done'

fg_signal "run 중 SIGTERM → 컨테이너가 정리 후 종료 (7)" e2e-fg-term TERM 7 TRAP-HANDLED "$ALPINE" sh -c "$TRAP_SH"
run_case "SIGTERM 으로 끝난 컨테이너는 -f 없이 rm" $GOCKER rm e2e-fg-term
fg_signal "run 중 SIGINT → 컨테이너가 정리 후 종료 (7)" e2e-fg-int INT 7 TRAP-HANDLED "$ALPINE" sh -c "$TRAP_SH"
run_case "SIGINT 로 끝난 컨테이너는 -f 없이 rm" $GOCKER rm e2e-fg-int
fg_signal "run 중 SIGHUP(터미널 창이 닫힘) → 컨테이너가 정리 후 종료 (7)" e2e-fg-hup HUP 7 TRAP-HANDLED "$ALPINE" sh -c "$TRAP_SH"
run_case "SIGHUP 으로 끝난 컨테이너는 -f 없이 rm" $GOCKER rm e2e-fg-hup
# sleep은 PID 1이라 SIGTERM을 무시한다 → 유예 시간 뒤 SIGKILL → 137
fg_signal "run 중 SIGTERM, 컨테이너가 무시 → SIGKILL (137)" e2e-fg-kill TERM 137 '' "$ALPINE" sleep 300
run_case "SIGKILL 로 끝난 컨테이너는 -f 없이 rm" $GOCKER rm e2e-fg-kill
fg_signal "run --rm 중 SIGTERM → 정리 기회를 준 뒤 삭제 (7)" e2e-fg-rm TERM 7 TRAP-HANDLED --rm "$ALPINE" sh -c "$TRAP_SH"
n=$((n + 1))
if [ -z "$($GOCKER ps -a -q)" ]; then
  echo "PASS  시그널 테스트 후 남은 컨테이너 없음"
else
  echo "FAIL  시그널 테스트 후 컨테이너가 남음"
  FAILED+=("시그널 테스트 후 컨테이너가 남음")
fi

# --- 11. shim: gocker가 끝난 뒤에도 백그라운드 컨테이너의 종료 코드를 기록한다 ---
run_case "run -d (exit 7)" $GOCKER run -d --name e2e-exit $ALPINE sh -c 'sleep 0.5; exit 7'
XID=$LAST_OUT
wait_exit e2e-exit
expect_eq "run -d 컨테이너의 종료 코드 기록" 7 "$(exit_of e2e-exit)"
sleep 0.2
expect_eq "컨테이너가 끝나면 shim도 끝남" "" "$(pgrep -f "^gocker shim $XID\$")"
run_case "종료된 컨테이너 rm" $GOCKER rm e2e-exit

run_case "create (exit 5)" $GOCKER create --name e2e-exit2 $ALPINE sh -c 'exit 5'
run_case "start (exit 5)" $GOCKER start e2e-exit2
wait_exit e2e-exit2
expect_eq "create + start 컨테이너의 종료 코드 기록" 5 "$(exit_of e2e-exit2)"
run_case "종료된 컨테이너 rm" $GOCKER rm e2e-exit2

run_case "run -d" $GOCKER run -d --name e2e-kill $ALPINE sleep 300
run_case "stop -t 1" $GOCKER stop -t 1 e2e-kill
expect_eq "stop 직후 종료 코드 확인 (SIGKILL=137)" 137 "$(exit_of e2e-kill)"
run_case "중지된 컨테이너 rm" $GOCKER rm e2e-kill

# shim이 SIGTERM을 받으면(시스템 종료 등) 컨테이너에 정리할 기회를 주고 종료 코드를 남긴다
run_case "run -d (SIGTERM 처리)" $GOCKER run -d --name e2e-term $ALPINE sh -c "$TRAP_SH"
XID=$LAST_OUT
sleep 0.3 # 컨테이너 안의 셸이 trap을 설치할 시간
pkill -TERM -f "^gocker shim $XID\$"
wait_exit e2e-term
expect_eq "shim에 SIGTERM → 컨테이너가 정리 후 종료 (7)" 7 "$(exit_of e2e-term)"
run_case "종료된 컨테이너 rm" $GOCKER rm e2e-term

# shim이 강제로 죽으면 종료 코드만 잃고, 컨테이너는 계속 실행되며 관리할 수 있다
run_case "run -d" $GOCKER run -d --name e2e-orphan $ALPINE sleep 300
XID=$LAST_OUT
pkill -KILL -f "^gocker shim $XID\$"
expect_contains "shim이 강제로 죽어도 컨테이너는 running" "$XID" $GOCKER ps -q
run_case "shim이 없는 컨테이너 stop" $GOCKER stop -t 1 e2e-orphan
expect_eq "shim이 없으면 종료 코드를 알 수 없음" - "$(exit_of e2e-orphan)"
run_case "shim이 없는 컨테이너 rm" $GOCKER rm e2e-orphan

# --- 12. 백그라운드 컨테이너의 가상 터미널: shim이 컨테이너가 끝날 때까지 유지하고, 출력을 container.log에 남긴다 ---
run_case "run -d -t (셸)" $GOCKER run -d -t --name e2e-tty $ALPINE sh
XID=$LAST_OUT
sleep 1
expect_contains "run -d -t 컨테이너가 계속 running" "$XID" $GOCKER ps -q
run_case "run -d -t 컨테이너 stop" $GOCKER stop -t 1 e2e-tty
expect_eq "run -d -t 컨테이너의 종료 코드 기록 (SIGKILL=137)" 137 "$(exit_of e2e-tty)"
run_case "run -d -t 컨테이너 rm" $GOCKER rm e2e-tty

run_case "create -t" $GOCKER create -t --name e2e-tty2 $ALPINE sh -c '[ -t 1 ] && echo IS-TTY; seq 1 50000; exit 6'
XID=$LAST_OUT
run_case "create -t 컨테이너 start" $GOCKER start e2e-tty2
wait_exit e2e-tty2
expect_eq "create -t 컨테이너의 종료 코드 기록" 6 "$(exit_of e2e-tty2)"
expect_eq "터미널 출력이 로그에 끝까지 남음" "IS-TTY 50000" "$($GOCKER logs "$XID" | tr -d '\r' | sed -n '1p;$p' | xargs)"
run_case "create -t 컨테이너 rm" $GOCKER rm e2e-tty2

# --- 13. logs: 백그라운드 컨테이너의 출력을 시각, 출처와 함께 남기고 보여 준다 ---
run_case "run -d (출력)" $GOCKER run -d --name e2e-logs $ALPINE sh -c 'echo out-1; echo err-1 >&2; sleep 1; echo out-2'
sleep 0.3
expect_contains "실행 중인 컨테이너의 logs" "^out-1$" $GOCKER logs e2e-logs
expect_contains "logs -f 는 끝날 때까지 이어서 표시" "^out-2$" $GOCKER logs -f e2e-logs
expect_contains "logs -t 는 줄마다 시각을 표시" "^20[0-9-]*T[0-9:.]*Z out-1$" $GOCKER logs -t e2e-logs
expect_eq "표준 에러로 나온 출력은 표준 에러로 표시" "err-1" "$($GOCKER logs e2e-logs 2>&1 >/dev/null)"
run_case "logs 확인한 컨테이너 rm" $GOCKER rm e2e-logs
run_case "run (포그라운드)" $GOCKER run --name e2e-nolog $ALPINE true
expect_exit "포그라운드 컨테이너의 logs 는 없다고 알림" 1 $GOCKER logs e2e-nolog
run_case "포그라운드 컨테이너 rm" $GOCKER rm e2e-nolog

# --- 14. attach: 실행 중인 백그라운드 컨테이너에 붙었다가, 컨테이너를 그대로 두고 빠져나온다 ---
# press <gocker 명령> <키...> : 100x30 터미널에서 gocker를 실행하고 키를 차례로 누르는 셸 명령을 만든다
press() {
  local cmd="$1" keys="" k; shift
  for k in "$@"; do keys+="printf '$k'; sleep 0.3; "; done
  echo "{ sleep 0.5; $keys } | script -qec 'stty cols 100 rows 30; $GOCKER $cmd' /dev/null"
}
DETACH='\020\021' # Ctrl+P, Ctrl+Q
run_case "run -d -t (셸)" $GOCKER run -d -t --name e2e-att $ALPINE sh
expect_contains "attach: 터미널 크기 전달" "^30 100" sh -c "$(press "attach e2e-att" 'stty size\r' "$DETACH")"
expect_contains "빠져나온 뒤에도 running" "e2e-att" $GOCKER ps
expect_contains "다시 붙으면 프롬프트가 바로 보임" "/ # " sh -c "$(press "attach e2e-att" "$DETACH")"
expect_exit "붙은 채로 셸을 끝내면 그 종료 코드로 끝남" 7 sh -c "$(press "attach e2e-att" 'exit 7\r')"
expect_eq "컨테이너의 종료 코드 기록" 7 "$(exit_of e2e-att)"
expect_exit "끝난 컨테이너에는 붙을 수 없음" 1 $GOCKER attach e2e-att
run_case "attach 확인한 컨테이너 rm" $GOCKER rm e2e-att
run_case "run -d --rm (터미널 없음)" $GOCKER run -d --rm --name e2e-att2 $ALPINE sh -c 'sleep 1; echo late; exit 4'
expect_exit "터미널 없는 컨테이너의 출력과 종료 코드" 4 $GOCKER attach e2e-att2
expect_eq "attach가 받은 출력" "late" "$(cat "$TMP/$n.log")"
expect_eq "--rm 컨테이너는 attach가 끝나면 지워져 있음" "" "$($GOCKER ps -a -q)"
expect_contains "run -t: 처음부터 터미널 크기가 같음" "^30 100" sh -c "$(press "run -t --rm $ALPINE stty size")"
run_case "run -t --rm | head: 받는 쪽이 먼저 끝남" bash -c "$GOCKER run -t --rm $ALPINE yes | head -n 1"
expect_eq "그래도 컨테이너가 남지 않음" "" "$($GOCKER ps -a -q)"
expect_eq "남은 shim 없음" "" "$(pgrep --ns $$ --nslist mnt -x gocker-shim)"

# --- 이미지 받기 → 목록 → 다시 받기 → 삭제 (네트워크 필요, containerd 불필요) ---
# 익명 다운로드 횟수 제한이 있는 Docker Hub 대신 quay.io의 작은 이미지를 쓴다
E2E_IMG=quay.io/prometheus/busybox:latest
$GOCKER rmi $E2E_IMG >/dev/null 2>&1   # 이미 받아 둔 이미지가 있어도 "처음 받는" 상황에서 시작한다
expect_contains "pull" "다운로드 완료" $GOCKER pull $E2E_IMG
expect_contains "pull 후 images에 존재" "$E2E_IMG" $GOCKER images
expect_contains "다시 pull하면 최신 상태" "이미 최신입니다" $GOCKER pull $E2E_IMG
expect_contains "rmi" "$E2E_IMG 삭제" $GOCKER rmi $E2E_IMG
expect_exit "삭제한 이미지를 다시 rmi하면 실패" 1 $GOCKER rmi $E2E_IMG
expect_exit "존재하지 않는 태그 pull은 실패" 1 $GOCKER pull quay.io/prometheus/busybox:gocker-no-such-tag

# --- 결과 ---
echo
if [ ${#FAILED[@]} -eq 0 ]; then
  echo "모든 테스트 통과 (${n}개)"
  exit 0
fi
echo "실패한 명령어 (${#FAILED[@]}개):"
printf '  - %s\n' "${FAILED[@]}"
{
  echo "### 실패한 명령어"
  printf -- '- `%s`\n' "${FAILED[@]}"
} >> "${GITHUB_STEP_SUMMARY:-/dev/null}"
exit 1
