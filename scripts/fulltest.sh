#!/usr/bin/env bash
# gocker 전체 명령어 / 플래그 테스트 (root 필요). 결과는 $OUT/results.tsv 에 한 줄씩 기록한다.
# 사용법: go build -o gocker . && sudo bash scripts/fulltest.sh
# 필요한 것: runc, containerd(ctr), jq, script(1), 네트워크, assets/alpine-minirootfs.tar.gz. 호스트에 있던 컨테이너는 건드리지 않지만 (isolate.sh), 테스트 도중 containerd를 잠시 멈추고 호스트의 이미지 중 alpine은 지웠다가 다시 받고 busybox(Docker Hub, quay.io)는 지운다.
# 실패해도 멈추지 않고 끝까지 진행한다.
set -u
. "$(dirname "$0")/isolate.sh"
set -a   # 이후 대입하는 변수는 모두 export: 테스트 명령 문자열(서브셸)에서 참조할 수 있도록

cd "$(dirname "$0")/.." || exit 1   # 저장소 루트 (기본 이미지 경로 assets/ 가 작업 디렉터리 기준이다)
OUT="${OUT:-/tmp/gocker-fulltest}"   # 결과와 테스트별 출력이 저장되는 곳 (실행할 때마다 비운다)
rm -rf "$OUT"; mkdir -p "$OUT"
RES="$OUT/results.tsv"; : > "$RES"
H="$OUT/helpers.sh"

cat > "$H" <<'EOF'
G=./gocker
ROOT=/var/lib/gocker
st()    { jq -r '.state' "$ROOT/state/$1.json"; }                      # 저장된 상태
ec()    { jq -r '.exitCode // "none"' "$ROOT/state/$1.json"; }         # 저장된 종료 코드
cmdof() { jq -r '.command | join(" ")' "$ROOT/state/$1.json"; }
imgof() { jq -r '.image' "$ROOT/state/$1.json"; }
obs()   { $G ps -a | awk -v id="$1" '$1==id{print $3}'; }              # ps가 보여주는 상태
cpid()  { $G ps -a | awk -v id="$1" '$1==id{print $4}'; }
nameof(){ $G ps -a | awk -v id="$1" '$1==id{print $2}'; }
idof()  { $G ps -a | awk -v n="$1" '$2==n{print $1}'; }                # 이름 → ID
count() { $G ps -a -q | wc -l; }
clog()  { $G logs "$1"; }
tlog()  { clog "$1" | tr -d '\r'; }                                      # 터미널 출력은 줄 끝이 CRLF다
shimof(){ pgrep -f "^gocker shim $1\$"; }                              # 컨테이너를 맡은 shim의 PID
nshim() { pgrep --ns $$ --nslist mnt -xc gocker-shim; }                   # shim 수 (호스트의 shim은 세지 않는다)
waitec(){ for _ in $(seq 100); do [ "$(ec "$1")" != none ] && return; sleep 0.05; done; echo "no exit code after 5s"; return 1; }  # 종료 코드가 기록될 때까지
par()   { seq "$1" | xargs -P 4 -I{} bash -c ". $H; $2"; }                # $2를 $1번, 4개씩 동시에. 하나라도 실패하면 실패
stop43(){ # SIGTERM을 받으면 43으로 끝나는 컨테이너를 stop하고, 반환 직후 종료 코드를 확인한다
  local id; id=$($G run -d alpine sh -c 'trap "exit 43" TERM; echo READY; while :; do sleep 0.05; done') || return 1
  until clog "$id" | grep -q READY; do sleep 0.02; done
  $G stop -t 10 "$id" >/dev/null && eq "$(ec "$id")" 43
}
fgrun(){ # fgrun <이름> [run 옵션...] : 다른 터미널의 포그라운드 run. 컨테이너가 SIGTERM을 받으면 43으로 끝날 준비가 될 때까지 기다린다. gocker의 PID는 FG, 컨테이너 ID는 FGID
  local n=$1; shift
  $G run --name "$n" "$@" alpine sh -c 'trap "exit 43" TERM; echo READY; while :; do sleep 0.05; done' >"$OUT/$n.out" 2>&1 </dev/null & FG=$!
  until grep -q READY "$OUT/$n.out" && FGID=$(idof "$n") && [ "$(st "$FGID")" = RUNNING ]; do sleep 0.02; done
}
fgend() { wait "$FG"; eq "$?" "$1"; }                                   # 포그라운드 run의 종료 코드
fgstop43(){ fgrun "r-fgstop-$BASHPID"; $G stop -t 10 "$FGID" >/dev/null && eq "$(ec "$FGID")" 43 && fgend 43; }
fgautostop(){ # stop이 반환하면 이미 지워져 있어 같은 이름을 곧바로 다시 쓸 수 있어야 한다
  local n=a-fgstop-$BASHPID; fgrun "$n" --rm
  $G stop -t 10 "$FGID" >/dev/null && gone "$FGID" && $G create --name "$n" alpine >/dev/null && fgend 43
}
fgautokill(){ fgrun "a-fgkill-$BASHPID" --rm; $G rm -f "$FGID" >/dev/null && gone "$FGID" && fgend 137; }
hup43(){ # 포그라운드 run의 프로세스 그룹에 SIGHUP을 연달아 보낸다 (sudo와 셸이 창이 닫힐 때 하는 일)
  local n=r-hup-$BASHPID p rc
  setsid $G run --rm --name "$n" alpine sh -c 'trap "exit 43" TERM; echo READY; while :; do sleep 0.05; done' >"$OUT/$n.out" 2>&1 & p=$!
  until grep -q READY "$OUT/$n.out" && [ "$(st "$(idof "$n")")" = RUNNING ]; do sleep 0.02; done   # runc start까지 끝난 뒤에 보낸다
  kill -HUP -- -$p; for d in 0.001 0.003 0.01 0.03 0.1; do sleep $d; kill -HUP -- -$p 2>/dev/null; done
  wait $p; rc=$?; eq "$rc" 43 && eq "$(idof "$n")" "" || { cat "$OUT/$n.out"; return 1; }
}
rmgone(){ local id; id=$($G run -d alpine sleep 300) && $G rm -f "$id" >/dev/null && gone "$id"; }
scope43(){ # systemd가 shim이 속한 cgroup 전체를 정리하는 상황(시스템 종료, 로그아웃). 컨테이너가 스스로 정리하고 43으로 끝나야 한다
  local u=gk-scope-$BASHPID id
  id=$(systemd-run --quiet --scope --unit="$u" -p SendSIGHUP=yes $G run -d alpine sh -c 'trap "exit 43" TERM; echo READY; while :; do sleep 0.05; done') || return 1
  until clog "$id" | grep -q READY; do sleep 0.02; done
  systemctl stop "$u.scope"; waitec "$id" && eq "$(ec "$id")" 43
}
closetty(){ # closetty <이름> <gocker run 인자...> : 터미널에서 실행하다가 창을 닫는다. script가 죽으면 커널이 그 터미널의 gocker에 SIGHUP을 보낸다
  local name=$1 p; shift
  script -qec "$G run --name $name $*" /dev/null >"$OUT/$name.tty" 2>&1 </dev/null & p=$!
  for _ in $(seq 100); do [ "$(obs "$(idof "$name")")" = RUNNING ] && break; sleep 0.05; done
  sleep 0.3; kill -KILL $p                                               # 컨테이너 안의 셸이 trap을 설치할 시간을 준 뒤 닫는다
}
waitfg(){ for _ in $(seq 100); do pgrep -f "gocker run --name $1 " >/dev/null || return 0; sleep 0.05; done; echo "gocker still running"; return 1; }
ttylog(){ # 종료 코드가 보이자마자 로그를 읽어도 마지막 출력까지 들어 있어야 한다
  local id; id=$($G run -d -t alpine seq 1 20000) || return 1
  until [ "$(ec "$id")" != none ]; do :; done
  eq "$(tlog "$id" | tail -n 1)" 20000
}
waitgone(){ for _ in $(seq 100); do [ -e "$ROOT/state/$1.json" ] || { gone "$1"; return; }; sleep 0.05; done; echo "not removed after 5s"; return 1; }  # 스스로 지워질 때까지
autorm(){ local id; id=$($G run -d --rm alpine true) && waitgone "$id"; }
autostop(){ local id; id=$($G run -d --rm alpine sleep 300) && $G stop -t 1 "$id" >/dev/null && gone "$id"; }
autokill(){ local id; id=$($G run -d --rm alpine sleep 300) && $G rm -f "$id" >/dev/null && gone "$id"; }
autoscope(){ # systemd가 shim의 cgroup을 정리해도 컨테이너가 스스로 정리하고, 삭제까지 끝난다
  local u=gk-autorm-$BASHPID id
  id=$(systemd-run --quiet --scope --unit="$u" -p SendSIGHUP=yes $G run -d --rm alpine sh -c 'trap "sleep 0.2; exit 0" TERM; echo READY; while :; do sleep 0.05; done') || return 1
  until clog "$id" | grep -q READY; do sleep 0.02; done
  systemctl stop "$u.scope"; waitgone "$id"
}
pipelog(){ # 종료 코드가 보이자마자 읽어도 표준 출력과 표준 에러가 모두 끝까지 들어 있어야 한다
  local id; id=$($G run -d alpine sh -c 'seq 1 20000; seq 1 100 >&2') || return 1
  until [ "$(ec "$id")" != none ]; do :; done
  eq "$(clog "$id" 2>/dev/null | tail -n 1)" 20000 && eq "$(clog "$id" 2>&1 >/dev/null | tail -n 1)" 100
}
rmtty() { local id; id=$($G run -d -t alpine sh) && $G rm -f "$id" >/dev/null && gone "$id"; }
DETACH='\020\021'                                                         # Ctrl+P, Ctrl+Q
term()  { # term <명령> <키...> : 100x30 터미널에서 명령을 실행하고 키를 차례로 누른다. 키 대신 @열x행 이면 창 크기를 바꾼다. 화면을 출력하고 명령의 종료 코드를 반환한다
  local cmd="$1" f k; shift; f=$(mktemp -u "$OUT/tty.XXXXXX")
  { until [ -s "$f" ]; do sleep 0.02; done; sleep 0.5
    for k; do
      case "$k" in @*) k=${k#@}; stty -F "$(cat "$f")" cols "${k%x*}" rows "${k#*x}";; *) printf "$k";; esac
      sleep 0.3
    done
  } | script -qec "stty cols 100 rows 30; tty >$f; $cmd" /dev/null | tr -d '\r'
  return "${PIPESTATUS[1]}"
}
autoattach(){ # attach가 끝났을 때는 --rm 컨테이너가 이미 지워져 있어야 한다
  local id; id=$($G run -d --rm alpine sh -c 'sleep 0.3; exit 8') || return 1
  $G attach "$id"; eq "$?" 8 && gone "$id"
}
endattach(){ # 컨테이너가 끝나는 순간에 붙는다. 종료 코드를 받거나, 이미 끝났다고 알려야 한다
  local id rc; id=$($G run -d alpine sh -c "sleep 0.0$1; exit 5") || return 1
  timeout 10 $G attach "$id" 2>"$OUT/$id.err"; rc=$?
  [ $rc = 5 ] || { [ $rc = 1 ] && grep -q "실행 중이 아닙니다" "$OUT/$id.err"; } || { echo "rc=$rc"; cat "$OUT/$id.err"; return 1; }
}
gap()   { $G logs -t "$1" | awk '{split($1, p, /[T:Z]/); s = p[2]*3600 + p[3]*60 + p[4]; if (NR > 1 && s - last > max) max = s - last; last = s} END{printf "%.2f\n", max}'; }  # 로그의 이웃한 두 줄 사이 가장 긴 시간 (초)
fulldisk(){ # 로그를 쓸 디스크가 가득 찬 상황. 호출하는 쪽이 만든 마운트 네임스페이스 안에서만 작은 디스크로 바꾼다
  mount -t tmpfs -o size=16m tmpfs "$ROOT/containers" || return 1
  local id; id=$($G run -d -t alpine sh -c 'dd if=/dev/zero bs=4k count=5000 2>/dev/null; exit 9') || return 1
  waitec "$id" && df "$ROOT/containers" | tail -n 1 && eq "$(ec "$id")" 9 && $G rm "$id"
}
gone()  {
  [ ! -e "$ROOT/state/$1.json" ] || { echo "record remains"; return 1; }
  [ ! -e "$ROOT/state/$1.lock" ] || { echo "lock file remains"; return 1; }
  [ ! -e "$ROOT/containers/$1" ] || { echo "bundle remains"; return 1; }
  ! runc list -q 2>/dev/null | grep -qx "$1" || { echo "runc container remains"; return 1; }
  ! shimof "$1" >/dev/null || { echo "shim remains"; return 1; }
}
eq()    { [ "$1" = "$2" ] || { echo "got '$1', want '$2'"; return 1; }; }
nrec()  { ls "$ROOT/state" 2>/dev/null | grep -c ".json$"; }           # 레코드 수
nbun()  { ls "$ROOT/containers" 2>/dev/null | wc -l; }                   # 번들 수
nrunc() { runc list -q 2>/dev/null | wc -l; }                            # runc 컨테이너 수
snap()  { echo "ps=$(count) bundles=$(nbun) records=$(nrec) runc=$(nrunc) shim=$(nshim)"; }  # 리소스 스냅샷
EOF
. "$H"

ms() { echo $(( $(date +%s%N) / 1000000 )); }
esc() { head -c 500 | tr '\t\r' '  ' | sed ':a;N;$!ba;s/\n/ | /g'; }

# rec ID SECTION DESC CMD EXPECT RC DUR VERDICT REASON OUTFILE
rec() {
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$1" "$2" "$3" "$(printf '%s' "$4" | tr '\t\n' '  ')" "$5" "$6" "$7" "$8" "$9" "$(esc < "${10}")" >> "$RES"
  printf '%-7s %-5s %s (rc=%s, %sms)%s\n' "$8" "$1" "$3" "$6" "$7" "${9:+  <- $9}"
}

# t ID SECTION DESC EXP_RC PATTERN CMD
#   EXP_RC  : 숫자 | nz(0이 아님) | any
#   PATTERN : 출력에 있어야 하는 ERE ('' 이면 검사 안 함, '!'로 시작하면 있으면 안 되는 패턴)
#   EXP_RC=any 이고 PATTERN='' 이면 판정 없이 관찰(INFO)로 기록한다.
t() {
  local id="$1" sec="$2" desc="$3" exp="$4" pat="$5" cmd="$6"
  local tmo="${TMO:-60}"
  OUTF="$OUT/$id.out"
  local t0; t0=$(ms)
  timeout -k 5 "$tmo" bash -c ". $H; $cmd" >"$OUTF" 2>&1 </dev/null
  RC=$?
  DUR=$(( $(ms) - t0 ))
  local verdict=PASS reason=""
  case "$exp" in
    any) ;;
    nz)  [ "$RC" -ne 0 ] || { verdict=FAIL; reason="종료 코드 0 (실패해야 함)"; } ;;
    *)   [ "$RC" -eq "$exp" ] || { verdict=FAIL; reason="종료 코드 $RC (기대 $exp)"; } ;;
  esac
  if [ -n "$pat" ]; then
    if [ "${pat:0:1}" = "!" ]; then
      if grep -qE -- "${pat:1}" "$OUTF"; then verdict=FAIL; reason="${reason:+$reason; }출력에 없어야 할 '${pat:1}' 있음"; fi
    else
      if ! grep -qE -- "$pat" "$OUTF"; then verdict=FAIL; reason="${reason:+$reason; }출력에 '$pat' 없음"; fi
    fi
  fi
  if [ "$DUR" -ge $(( tmo * 1000 )) ]; then verdict=FAIL; reason="${reason:+$reason; }시간 초과(${tmo}s)"; fi
  if [ "$exp" = any ] && [ -z "$pat" ]; then verdict=INFO; fi
  rec "$id" "$sec" "$desc" "$cmd" "$exp${pat:+ / $pat}" "$RC" "$DUR" "$verdict" "$reason" "$OUTF"
}

# durchk ID SECTION DESC LO HI : 직전 t의 소요 시간(ms) 검사
durchk() {
  local v=PASS r=""
  if [ "$DUR" -lt "$4" ] || [ "$DUR" -gt "$5" ]; then v=FAIL; r="소요 ${DUR}ms (기대 $4~$5ms)"; fi
  echo "duration=${DUR}ms" > "$OUT/$1.out"
  rec "$1" "$2" "$3" "(직전 명령의 소요 시간)" "$4~$5ms" "-" "$DUR" "$v" "$r" "$OUT/$1.out"
}

# blocked ID SECTION DESC CMD REASON : 선행 단계 실패로 실행하지 못한 테스트
blocked() {
  echo "not executed" > "$OUT/$1.out"
  rec "$1" "$2" "$3" "$4" "-" "-" "0" "BLOCKED" "$5" "$OUT/$1.out"
}

last() { tail -n 1 "$OUTF" | tr -d '\r'; }

# 분리된 저장소 안이므로 이번 실행이 만든 컨테이너만 지운다
clean() {
  $G ps -a -q 2>/dev/null | xargs -r $G rm -f >/dev/null 2>&1
  runc list -q 2>/dev/null | xargs -r -n1 runc delete -f >/dev/null 2>&1
}

restore_containerd() { systemctl start containerd >/dev/null 2>&1; }
# containerd는 분리되지 않으므로, 실행마다 다른 이름과 네임스페이스를 쓰고 그것만 지운다
CTR=gk-exec-$$-$RANDOM; CTR_NS=gocker-test-$$-$RANDOM
clean_containerd() {
  local ns
  for ns in default "$CTR_NS"; do
    ctr -n "$ns" task rm -f "$CTR" >/dev/null 2>&1
    ctr -n "$ns" container rm "$CTR" >/dev/null 2>&1
  done
  ctr -n "$CTR_NS" images ls -q 2>/dev/null | xargs -r ctr -n "$CTR_NS" images rm --sync >/dev/null 2>&1
  ctr namespaces rm "$CTR_NS" >/dev/null 2>&1
}
trap 'isolate_kill; restore_containerd; clean_containerd; isolate_cleanup' EXIT

clean
IMG=assets/alpine-minirootfs.tar.gz

############################################################ 전역
S=전역
t G01 $S "인자 없이 실행하면 사용법 출력"            0  'Usage: gocker'     '$G'
t G02 $S "help"                                       0  'Usage: gocker'     '$G help'
t G03 $S "-h"                                         0  'Usage: gocker'     '$G -h'
t G04 $S "--help"                                     0  'Usage: gocker'     '$G --help'
t G05 $S "알 수 없는 명령어는 실패"                  nz '알 수 없는 명령어' '$G frobnicate'
t G06 $S "create -h (도움말은 성공으로 끝나야 함)"   0  'Usage: gocker create' '$G create -h'
t G07 $S "start -h"                                   0  'Usage: gocker start'  '$G start -h'
t G08 $S "run -h"                                     0  'Usage: gocker run'    '$G run -h'
t G09 $S "stop -h"                                    0  'Usage: gocker stop'   '$G stop -h'
t G10 $S "ps -h"                                      0  'Usage: gocker ps'     '$G ps -h'
t G11 $S "rm -h"                                      0  'Usage: gocker rm'     '$G rm -h'
t G12 $S "정의되지 않은 플래그는 실패"               nz 'flag provided but not defined' '$G ps --bogus'

############################################################ create
S=create
t C01 $S "create alpine → 12자리 ID 출력"            0 '^[0-9a-f]{12}$' '$G create alpine'
C1=$(last)
t C02 $S "생성 직후 상태는 CREATED, 기본 명령은 /bin/sh" 0 '' 'eq "$(obs $C1)" CREATED && eq "$(st $C1)" CREATED && eq "$(cmdof $C1)" "/bin/sh"'
t C03 $S "create: 이미지를 지정하지 않으면 실패"      nz '이미지를 지정해야' '$G create'
t C04 $S "이미지 이름과 기본 명령이 기록됨"           0 '' 'eq "$(imgof $C1)" docker.io/library/alpine:latest && eq "$(cmdof $C1)" "/bin/sh"'
t C05 $S "create alpine:latest sleep 300 → 명령 기록" 0 '^[0-9a-f]{12}$' '$G create alpine:latest sleep 300'
C5=$(last)
t C06 $S "지정한 명령이 기록됨"                       0 '' 'eq "$(cmdof $C5)" "sleep 300"'
t C07 $S "--name 지정"                                0 '^[0-9a-f]{12}$' '$G create --name c-web alpine sleep 300'
C7=$(last)
t C08 $S "ps -a에 이름 표시"                          0 '' 'eq "$(nameof $C7)" c-web'
SNAP=$(snap)
t C09 $S "같은 --name 으로 create 하면 거부"          nz 'already in use' '$G create --name c-web alpine sleep 300'
t C10 $S "거부된 create는 흔적을 남기지 않음"         0 '' 'eq "$(snap)" "$SNAP"'
t C11 $S "--hostname 지정"                            0 '^[0-9a-f]{12}$' '$G create --hostname h-create alpine hostname'
C11=$(last)
t C12 $S "--hostname 이 컨테이너에 적용됨 (start 후 로그 확인)" 0 '^h-create$' '$G start $C11 >/dev/null && sleep 1 && clog $C11'
t C13 $S "--rootfs 로 아카이브 지정 (인자는 모두 명령)" 0 '^[0-9a-f]{12}$' '$G create --rootfs $IMG sleep 300'
C13=$(last)
t C14 $S "--rootfs 사용 시 이미지/명령 기록"          0 '' 'eq "$(imgof $C13)" "$IMG" && eq "$(cmdof $C13)" "sleep 300"'
t C15 $S "아카이브를 이미지 자리에 쓰면 --rootfs 안내" nz '--rootfs' '$G create $IMG echo hi'
SNAP=$(snap)
t C16 $S "존재하지 않는 --rootfs 는 실패"             nz '' '$G create --rootfs /nonexistent/rootfs.tar.gz sh'
t C17 $S "실패한 create는 롤백되어 흔적이 없음"       0 '' 'eq "$(snap)" "$SNAP"'
t C18 $S "존재하지 않는 실행 파일은 실패 (runc create 단계)" nz '' '$G create alpine /no/such/binary'
t C19 $S "runc create 실패 후 롤백되어 흔적이 없음"   0 '' 'eq "$(snap)" "$SNAP"'
t C20 $S "create -t (거부하지 않음)"                  0 '^[0-9a-f]{12}$' '$G create -t alpine sh'
C20=$(last)
t C21 $S "create -t 컨테이너를 start 하면 RUNNING"    0 '' '$G start $C20 && sleep 1 && eq "$(obs $C20)" RUNNING'
t C22 $S "존재하지 않는 이미지는 실패하고 흔적이 없음" 0 '' 's=$(snap); ! $G create gocker-no-such-image-xyz && eq "$(snap)" "$s"'
t C23 $S "정의되지 않은 플래그는 실패"                nz 'flag provided but not defined' '$G create --bogus alpine'
t C24 $S "create -e, -w, --entrypoint 가 start 때 적용됨" 0 '^/tmp:from-env$' 'id=$($G create -e V=from-env -w /tmp --entrypoint /bin/sh alpine -c "echo \$PWD:\$V") && $G start $id >/dev/null && sleep 1 && clog $id'
t C25 $S "config.json 은 root 만 읽을 수 있음"          0 '^600$' 'id=$($G create -e PASSWORD=secret alpine) && stat -c %a $ROOT/containers/$id/config.json'
clean

############################################################ start
S=start
SA=$($G create alpine sleep 300); SB=$($G create --name s-two alpine sleep 300); SC=$($G create alpine sleep 300)
SD=$($G create alpine sleep 300); SE=$($G create alpine sleep 300)
t S01 $S "start <ID>"                                 0 '' '$G start $SA'
t S02 $S "start 후 RUNNING, PID 기록, 프로세스 존재"  0 '' 'eq "$(obs $SA)" RUNNING && eq "$(st $SA)" RUNNING && p=$(cpid $SA) && [ "$p" -gt 0 ] && kill -0 "$p"'
t S03 $S "start <이름>"                               0 '' '$G start s-two && eq "$(obs $SB)" RUNNING'
t S04 $S "start <ID 접두어 6자>"                      0 '' '$G start ${SC:0:6} && eq "$(obs $SC)" RUNNING'
t S05 $S "3자 접두어는 인정하지 않음"                 nz 'not found' '$G start ${SD:0:3}'
t S06 $S "여러 컨테이너를 한 번에 start"              0 '' '$G start $SD $SE && eq "$(obs $SD)" RUNNING && eq "$(obs $SE)" RUNNING'
t S07 $S "이미 실행 중이면 실패"                      nz 'already running' '$G start $SA'
$G stop -t 1 $SA >/dev/null 2>&1
t S08 $S "STOPPED 컨테이너는 다시 start 불가"         nz 'cannot be started' '$G start $SA'
t S09 $S "존재하지 않는 컨테이너는 실패"              nz 'not found' '$G start no-such-container'
t S10 $S "인자 없으면 실패"                           nz '' '$G start'
SF=$($G create alpine sleep 300); SG=$($G create alpine sleep 300)
t S11 $S "여러 개 중 하나가 없으면 그 지점에서 중단"  nz 'not found' '$G start $SF no-such-container $SG'
t S12 $S "중단 전 대상은 시작됨, 이후 대상은 그대로"  0 '' 'eq "$(obs $SF)" RUNNING && eq "$(obs $SG)" CREATED'
SH=$($G create alpine true)
t S13 $S "곧바로 끝나는 명령: start 성공 후 STOPPED로 관측" 0 '' '$G start $SH && sleep 1 && eq "$(obs $SH)" STOPPED'
SI=$($G create alpine echo log-check)
t S14 $S "create/start 컨테이너의 출력은 container.log 에 기록" 0 '^log-check$' '$G start $SI >/dev/null && sleep 1 && clog $SI'
clean

############################################################ run
S=run
t R01 $S "포그라운드 run: 출력 전달"                  0 '^hello-run$' '$G run --name r-keep alpine echo hello-run'
t R02 $S "종료 후 컨테이너가 STOPPED로 남고 종료 코드 0 기록" 0 '' 'id=$(idof r-keep) && eq "$(st $id)" STOPPED && eq "$(ec $id)" 0'
SNAP=$(snap)
t R03 $S "--rm: 출력 전달"                            0 '^hi-rm$' '$G run --rm alpine echo hi-rm'
t R04 $S "--rm: 종료 후 흔적 없음"                    0 '' 'eq "$(snap)" "$SNAP"'
t R05 $S "종료 코드 전파 (exit 7)"                    7 '' "\$G run --rm alpine sh -c 'exit 7'"
t R06 $S "종료 코드 전파 + 기록 (exit 3, --rm 없음)"  3 '' "\$G run --name r-exit alpine sh -c 'exit 3'"
t R07 $S "종료 코드 3이 레코드에 기록됨"              0 '' 'eq "$(ec $(idof r-exit))" 3'
t R08 $S "-d: ID 출력 후 즉시 반환"                   0 '^[0-9a-f]{12}$' '$G run -d alpine sleep 300'
R8=$(last)
t R09 $S "-d: 백그라운드에서 RUNNING"                 0 '' 'eq "$(obs $R8)" RUNNING'
t R10 $S "-d --name"                                  0 '^[0-9a-f]{12}$' '$G run -d --name r-bg alpine sleep 300'
R10=$(last)
t R11 $S "-d --name: 이름으로 조회됨"                 0 '' 'eq "$(idof r-bg)" "$R10" && eq "$(obs $R10)" RUNNING'
SNAP=$(snap)
t R12 $S "-d --rm: 실행 중에는 보이고, 끝나면 지워짐" 0 '' 'id=$($G run -d --rm alpine sleep 1) && eq "$(obs $id)" RUNNING && waitgone $id'
t R13 $S "-d --rm: 지워진 뒤 흔적 없음"               0 '' 'eq "$(snap)" "$SNAP"'
t R14 $S "같은 --name 으로 run 하면 거부"             nz 'already in use' '$G run -d --name r-bg alpine sleep 300'
t R15 $S "이름 중복으로 거부된 run은 흔적 없음"       0 '' 'eq "$(snap)" "$SNAP"'
t R16 $S "-t: 가상 터미널로 실행"                     0 'tty-ok' 'script -qec "$G run -t --rm alpine echo tty-ok" /dev/null'
t R17 $S "-t: 컨테이너 stdout이 TTY"                  0 'IS_TTY' "script -qec \"\$G run -t --rm alpine sh -c '[ -t 1 ] && echo IS_TTY || echo NO_TTY'\" /dev/null"
t R18 $S "-t 없음: 컨테이너 stdout이 TTY가 아님"      0 'NO_TTY' "\$G run --rm alpine sh -c '[ -t 1 ] && echo IS_TTY || echo NO_TTY'"
t R19 $S "-t: 종료 코드 전파 (exit 9)"                9 '' "script -qec \"\$G run -t --rm alpine sh -c 'exit 9'\" /dev/null"
t R20 $S "-it: 표준 입력으로 셸 조작 (exit 4)"        4 'from-2-stdin' "printf 'echo from-\$((1+1))-stdin\\nexit 4\\n' | script -qec \"\$G run -it --rm alpine sh\" /dev/null"
t R21 $S "-i -t 를 따로 지정"                         4 'from-2-stdin' "printf 'echo from-\$((1+1))-stdin\\nexit 4\\n' | script -qec \"\$G run -i -t --rm alpine sh\" /dev/null"
t R22 $S "-i (TTY 없이 표준 입력 전달)"               0 '^piped-in$' 'echo piped-in | $G run -i --rm alpine cat'
t R23 $S "--hostname 지정"                            0 '^h-run$' '$G run --rm --hostname h-run alpine hostname'
t R24 $S "기본 호스트명은 gocker"                     0 '^gocker$' '$G run --rm alpine hostname'
t R25 $S "--rootfs 지정 (인자는 모두 명령)"           0 '^via-rootfs$' '$G run --rm --rootfs $IMG echo via-rootfs'
t R26 $S "run: 이미지를 지정하지 않으면 실패"         nz '이미지를 지정해야' '$G run --rm'
SNAP=$(snap)
t R27 $S "존재하지 않는 실행 파일은 실패"             nz '' '$G run --rm alpine /no/such/binary'
t R28 $S "실패한 run (--rm 없음)도 롤백되어 흔적 없음" 0 '' '$G run --name r-bad alpine /no/such/binary; [ $? -ne 0 ] && eq "$(snap)" "$SNAP" && eq "$(idof r-bad)" ""'
t R29 $S "이미지 뒤의 플래그는 컨테이너 명령의 인자"  0 'bin' '$G run --rm alpine ls -la /'
t R30 $S "PID 네임스페이스: 컨테이너 명령이 PID 1"    0 '^pid=1$' "\$G run --rm alpine sh -c 'echo pid=\$\$'"
t R31 $S "독립 rootfs (Alpine)"                       0 'Alpine' '$G run --rm alpine cat /etc/os-release'
t R32 $S "stderr 전달"                                0 '^to-err$' "\$G run --rm alpine sh -c 'echo to-err >&2'"
t R33 $S "기본 환경 변수 PATH"                        0 '/usr/local/sbin' "\$G run --rm alpine sh -c 'echo \$PATH'"
t R34 $S "-d: 출력은 container.log 에 기록"           0 '^to-log$' "id=\$(\$G run -d alpine sh -c 'echo to-log; sleep 300') && sleep 1 && clog \$id"
t R35 $S "-d -t: 백그라운드 TTY 컨테이너가 RUNNING"  0 '^[0-9a-f]{12}$' 'id=$($G run -d -t alpine sh) && echo "$id" && sleep 1 && eq "$(obs $id)" RUNNING'
t R36 $S "[관찰] -ti (묶은 단축 플래그)"              any '' '$G run -ti --rm alpine echo x; echo "rc=$?"'
# 포그라운드 run 중 gocker가 SIGINT/SIGTERM을 받으면 컨테이너에 SIGTERM → 2초 대기 → SIGKILL, gocker는 컨테이너의 종료 코드로 끝난다.
# timeout --preserve-status: timeout 자신의 124가 아니라 gocker의 종료 코드를 그대로 돌려받는다.
# sleep은 PID 1이라 SIGTERM을 무시하므로 SIGKILL로 끝난다 → 137
TMO=20 t R37 $S "포그라운드 run 중 SIGINT (--rm 없음) → 137로 종료" 137 '' 'timeout --preserve-status -s INT 2 $G run --name r-int alpine sleep 300'
durchk R41 $S "SIGINT 후 유예 시간(2초) 뒤 종료" 3500 8000
t R42 $S "SIGINT로 끝난 컨테이너: STOPPED, 종료 코드 137 기록, 프로세스 없음" 0 '' 'id=$(idof r-int) && eq "$(st $id)" STOPPED && eq "$(ec $id)" 137 && eq "$(cpid $id)" - && eq "$(runc state $id | jq -r .status)" stopped'
SNAP=$(snap)
TMO=20 t R38 $S "포그라운드 run --rm 중 SIGINT → 137로 종료, 컨테이너 정리됨" 137 '' 'timeout --preserve-status -s INT 2 $G run --rm --name r-int2 alpine sleep 300; rc=$?; sleep 1; eq "$(idof r-int2)" "" && eq "$(snap)" "$SNAP" && exit $rc'
# SIGTERM을 처리하는 컨테이너: 핸들러가 실행되고 그 종료 코드(43)로 끝나야 한다 (SIGKILL로 지우지 않는다)
TRAPCMD='trap "echo TRAP-TERM; exit 43" TERM INT; while :; do sleep 0.2; done'
SNAP=$(snap)
TMO=20 t R43 $S "run --rm 중 SIGTERM → 컨테이너 핸들러 실행, 43으로 종료" 43 'TRAP-TERM' 'timeout --preserve-status -s TERM 2 $G run --rm alpine sh -c "$TRAPCMD"'
t R44 $S "핸들러로 끝난 --rm 컨테이너도 정리됨"       0 '' 'eq "$(snap)" "$SNAP"'
TMO=20 t R45 $S "run -t 중 gocker 에 SIGTERM → 컨테이너에 SIGTERM 전달, 43으로 종료" 43 'TRAP-TERM' 'script -qec "timeout --preserve-status -s TERM 2 $G run -t --rm alpine sh -c \"\$TRAPCMD\"" /dev/null'
t R46 $S "-e: 환경 변수 전달"                         0 '^v1$' "\$G run --rm -e K=v1 alpine sh -c 'echo \$K'"
t R47 $S "-e 여러 번: 나중 값이 우선, 기본 PATH 는 유지" 0 '^v2 b /usr/local/sbin' "\$G run --rm -e K=v1 -e L=b -e K=v2 alpine sh -c 'echo \$K \$L \$PATH'"
t R48 $S "-e KEY: 현재 셸의 값을 전달"                0 '^from-shell$' "FT_HOST=from-shell \$G run --rm -e FT_HOST alpine sh -c 'echo \$FT_HOST'"
t R49 $S "-e: 이름이 빈 값은 거부"                    nz '이름이 비어' '$G run --rm -e =x alpine true'
t R50 $S "-w: 작업 디렉터리"                          0 '^/etc$' '$G run --rm -w /etc alpine pwd'
t R51 $S "-w: 상대 경로는 거부"                       nz 'absolute path' '$G run --rm -w etc alpine pwd'
t R52 $S "--entrypoint: 인자는 Entrypoint 뒤에 붙음"  0 '^a b$' '$G run --rm --entrypoint /bin/echo alpine a b'
t R53 $S "--entrypoint 만 주면 기본 명령(/bin/sh)을 쓰지 않음" 0 '^root$' '$G run --rm --entrypoint /usr/bin/whoami alpine'
t R54 $S "--entrypoint \"\" 에 명령도 없으면 거부"     nz 'no command specified' '$G run --rm --entrypoint "" alpine'
# 터미널 창이 닫히면 Ctrl+C와 같이 컨테이너를 중지하고 정리한다. HUPCMD는 정리하는 데 0.5초가 걸리는 컨테이너다
HUPCMD='trap "sleep 0.5; exit 43" TERM; while :; do sleep 0.1; done'
t R55 $S "터미널 창이 닫히면 컨테이너가 정리하고 종료 코드 기록" 0 '' 'closetty r-hup alpine sh -c "\"\$HUPCMD\"" && waitfg r-hup && id=$(idof r-hup) && eq "$(st $id)" STOPPED && eq "$(ec $id)" 43'
SNAP=$(snap)
t R56 $S "터미널 창이 닫혀도 --rm 이 동작 (TTY 없음, -it)"  0 '' 'closetty r-hup2 --rm alpine sleep 300 & closetty r-hup3 -it --rm alpine sh & wait; waitfg r-hup2 && waitfg r-hup3 && eq "$(snap)" "$SNAP"'
t R57 $S "SIGHUP이 연달아 와도 정리를 마침 (20번)"       0 '' 'par 20 hup43'
t R58 $S "nohup 으로 실행하면 SIGHUP에 멈추지 않음"      0 '^done$' 'nohup $G run --rm --name r-nohup alpine sh -c "sleep 1.5; echo done" & p=$!; sleep 0.8; kill -HUP $p; wait $p'
t R59 $S "-t: 출력을 받는 쪽이 느려도 끝까지 전달"      0 '^13500$' '$G run -t --rm alpine seq 1 13500 | (sleep 1.5; cat) | tr -d "\r" | tail -n 1'
t R60 $S "-t: 터미널을 모두 닫았다가 다시 열어도 출력 전달" 0 '^20000$' '$G run -t --rm alpine sh -c "exec <&- >&- 2>&-; sleep 0.5; seq 1 20000 >/dev/console" | tr -d "\r" | tail -n 1'
t R61 $S "-t: 처음부터 사용자 터미널과 크기가 같음"         0 '^30 100$' 'term "$G run -t --rm alpine stty size"'
t R62 $S "-it: 창 크기를 바꾸면 따라감"                     3 '^40 120$' 'term "$G run -it --rm alpine sh" @120x40 "stty size\r" "exit 3\r"'
SNAP=$(snap)
t R63 $S "-t --rm | head: 받는 쪽이 먼저 끝나도 컨테이너를 정리함" 0 '^143? ?0$' '$G run -t --rm alpine sh -c "trap \"exit 14\" TERM; while :; do echo y; sleep 0.05; done" | head -n 1; echo "${PIPESTATUS[*]}"; eq "$(snap)" "$SNAP"'
t R64 $S "-t | head (--rm 없음): 종료 코드 기록"            0 '!gocker:' '$G run -t --name r-head alpine yes | head -n 1; id=$(idof r-head) && eq "$(st $id)" STOPPED && eq "$(ec $id)" 137'
# 포그라운드 컨테이너를 밖에서 stop → 포그라운드 gocker는 128+SIGKILL=137로 종료
$G run --name r-fg alpine sleep 300 >"$OUT/R39.bg" 2>&1 </dev/null &
FG_JOB=$!
for _ in $(seq 1 50); do [ "$(obs "$(idof r-fg)")" = RUNNING ] && break; sleep 0.1; done
t R39 $S "포그라운드로 실행 중인 컨테이너를 다른 터미널에서 stop" 0 '' '$G stop -t 1 r-fg'
wait $FG_JOB; FG_RC=$?
t R40 $S "stop 당한 포그라운드 run 은 137 로 종료하고 종료 코드 기록" 0 '' 'eq "$FG_RC" 137 && eq "$(ec $(idof r-fg))" 137'
t R65 $S "포그라운드 컨테이너도 stop 직후 종료 코드를 읽을 수 있음 (20번, 4개씩 동시에)" 0 '' 'par 20 fgstop43'
# 받는 쪽이 읽지 않으면 gocker run은 남은 출력을 옮기지 못하고 기다린다. stop은 그것까지 기다리지 않는다
t R66 $S "-t --rm: 출력을 받는 쪽이 멈춰 있어도 stop이 반환하면 지워져 있음" 0 '' '$G run -t --rm --name r-stuck alpine yes | sleep 6 & until [ "$(obs "$(idof r-stuck)")" = RUNNING ]; do sleep 0.05; done; sleep 0.5; id=$(idof r-stuck); timeout 4 $G stop -t 1 $id && gone $id; rc=$?; wait; exit $rc'
# SIGSTOP은 Ctrl+Z로 멈춘 것과 같다
t R67 $S "gocker run이 멈춰 있으면 stop은 5초 뒤 에러로 알리고, 다시 움직이면 종료 코드 기록" 0 'has not finished' 'fgrun r-frozen; kill -STOP $FG; ! $G stop -t 1 $FGID && eq "$(obs $FGID)" STOPPED && eq "$(ec $FGID)" none; rc=$?; kill -CONT $FG; fgend 43 && eq "$(ec $FGID)" 43 && exit $rc'
clean

############################################################ stop
S=stop
TA=$($G run -d alpine sleep 300); TB=$($G run -d alpine sleep 300)
t T01 $S "stop -t 1 (SIGTERM 무시 → SIGKILL)"         0 '' '$G stop -t 1 $TA'
durchk T02 $S "-t 1: 약 1초 뒤 SIGKILL 로 종료" 900 4000
t T03 $S "stop 후 STOPPED 기록, runc 도 stopped, 프로세스 없음" 0 '' 'eq "$(st $TA)" STOPPED && eq "$(obs $TA)" STOPPED && eq "$(runc state $TA | jq -r .status)" stopped && eq "$(cpid $TA)" -'
t T04 $S "stop -t=2 (등호 형식)"                      0 '' '$G stop -t=2 $TB'
durchk T05 $S "-t=2: 약 2초 뒤 종료" 1900 5000
TC=$($G run -d alpine sh -c 'trap "exit 0" TERM; while :; do sleep 0.2; done')
t T06 $S "SIGTERM 을 처리하는 컨테이너는 곧바로 종료" 0 '' '$G stop -t 10 $TC && eq "$(st $TC)" STOPPED'
durchk T07 $S "정상 종료는 타임아웃을 기다리지 않음" 0 3000
TD=$($G run -d alpine sleep 300)
TMO=40 t T08 $S "stop (기본 타임아웃 10초)"            0 '' '$G stop $TD && eq "$(st $TD)" STOPPED'
durchk T09 $S "기본 타임아웃: 약 10초 뒤 SIGKILL" 9900 14000
TE=$($G run -d alpine sleep 300); TF=$($G run -d --name t-named alpine sleep 300); TG=$($G run -d alpine sleep 300)
t T10 $S "여러 컨테이너를 한 번에 stop"               0 '' '$G stop -t 1 $TE $TG && eq "$(st $TE)" STOPPED && eq "$(st $TG)" STOPPED'
t T11 $S "stop <이름>"                                0 '' '$G stop -t 1 t-named && eq "$(st $TF)" STOPPED'
TH=$($G run -d alpine sleep 300)
t T12 $S "stop <ID 접두어 6자>"                       0 '' '$G stop -t 1 ${TH:0:6} && eq "$(st $TH)" STOPPED'
t T13 $S "이미 STOPPED 인 컨테이너 stop 은 성공 (멱등)" 0 '' '$G stop -t 1 $TH'
TI=$($G create alpine sleep 300)
t T14 $S "CREATED (시작 전) 컨테이너 stop: 종료 코드는 남지 않음" 0 '' '$G stop -t 1 $TI && eq "$(st $TI)" STOPPED && eq "$(ec $TI)" none'
TJ=$($G run -d alpine true); sleep 1
t T15 $S "스스로 종료한 컨테이너는 STOPPED로 기록되어 있고 stop은 성공" 0 '' 'eq "$(st $TJ)" STOPPED && eq "$(ec $TJ)" 0 && $G stop -t 5 $TJ && eq "$(st $TJ)" STOPPED && eq "$(ec $TJ)" 0'
durchk T16 $S "스스로 종료한 컨테이너는 대기 없이 반환" 0 1500
t T17 $S "존재하지 않는 컨테이너는 실패"              nz 'not found' '$G stop no-such-container'
t T18 $S "인자 없으면 실패"                           nz '' '$G stop'
TK=$($G run -d alpine sleep 300)
t T19 $S "-t 0 은 거부"                               nz '1초 이상' '$G stop -t 0 $TK'
t T20 $S "-t -1 은 거부"                              nz '1초 이상' '$G stop -t -1 $TK'
t T21 $S "-t abc 는 거부"                             nz 'invalid value' '$G stop -t abc $TK'
t T22 $S "거부된 stop 은 컨테이너를 건드리지 않음"    0 '' 'eq "$(obs $TK)" RUNNING'
TL=$($G run -d alpine sleep 300)
t T23 $S "여러 개 중 하나가 없으면 그 지점에서 중단"  nz 'not found' '$G stop -t 1 $TK no-such-container $TL'
t T24 $S "중단 전 대상은 중지됨, 이후 대상은 그대로"  0 '' 'eq "$(st $TK)" STOPPED && eq "$(obs $TL)" RUNNING'
TMO=30 t T25 $S "stop 대기 중 SIGINT → 곧바로 실패로 반환" 124 'context canceled|interrupt' 'timeout -s INT 1 $G stop -t 30 $TL'
durchk T26 $S "SIGINT 후 30초를 기다리지 않음" 900 8000
t T27 $S "취소된 stop 은 STOPPED 로 기록하지 않음"    0 '' 'eq "$(st $TL)" RUNNING && eq "$(obs $TL)" RUNNING'
t T28 $S "detach 컨테이너의 종료 코드 기록"            0 '' 'eq "$(ec $TA)" 137 && eq "$(ec $TC)" 0'
clean

############################################################ ps
S=ps
t P01 $S "컨테이너가 없을 때 ps -a 는 헤더만 출력"    0 '' 'out=$($G ps -a); echo "$out"; eq "$(echo "$out" | wc -l)" 1'
t P02 $S "컨테이너가 없을 때 ps -q 는 빈 출력"        0 '' 'out=$($G ps -q); eq "$out" ""'
PC=$($G create --name p-created alpine sleep 300)
PR=$($G run -d --name p-running alpine sleep 300)
PS_=$($G run -d --name p-stopped alpine sleep 300); $G stop -t 1 $PS_ >/dev/null 2>&1
t P03 $S "ps: 실행 중인 컨테이너만"                   0 '' 'out=$($G ps); echo "$out"; echo "$out" | grep -q p-running && ! echo "$out" | grep -qE "p-created|p-stopped"'
t P04 $S "ps -a: 모든 상태"                           0 '' 'out=$($G ps -a); echo "$out"; eq "$(obs $PC)" CREATED && eq "$(obs $PR)" RUNNING && eq "$(obs $PS_)" STOPPED'
t P05 $S "ps --all"                                   0 '' 'eq "$($G ps --all | wc -l)" 4'
t P06 $S "헤더 열 구성"                               0 '^CONTAINER ID +NAME +STATUS +PID +EXIT CODE +CREATED +COMMAND' '$G ps -a'
t P07 $S "PID 열: 실행 중이면 숫자, 아니면 -"         0 '' '[ "$(cpid $PR)" -gt 0 ] && eq "$(cpid $PC)" - && eq "$(cpid $PS_)" -'
t P08 $S "ps -q: 실행 중인 ID만"                      0 '' 'eq "$($G ps -q)" "$PR"'
t P09 $S "ps -a -q: 모든 ID"                          0 '' 'out=$($G ps -a -q | sort | tr "\n" " "); want=$(printf "%s\n" $PC $PR $PS_ | sort | tr "\n" " "); eq "$out" "$want"'
t P10 $S "ps -q -a (순서 무관)"                       0 '' 'eq "$($G ps -q -a | wc -l)" 3'
t P11 $S "ps --all -q"                                0 '' 'eq "$($G ps --all -q | wc -l)" 3'
t P12 $S "추가 인자는 거부"                           nz '추가 인자' '$G ps extra'
t P13 $S "CREATED 열 표시 (N seconds ago)"            0 'seconds ago|minutes ago' '$G ps -a'
PL=$($G create alpine sh -c 'echo this-is-a-very-long-command-line-for-truncation')
t P14 $S "긴 명령은 30자로 잘려 ... 로 표시"          0 '\.\.\.$' '$G ps -a | awk -v id=$PL "\$1==id"'
t P15 $S "[관찰] ps -aq (묶은 단축 플래그)"           any '' '$G ps -aq; echo "rc=$?"'
t P16 $S "EXIT CODE 열: 끝났으면 종료 코드, 아니면 -"  0 '' 'x() { $G ps -a | awk -v id="$1" "\$1==id{print \$5}"; }; eq "$(x $PS_)" 137 && eq "$(x $PR)" - && eq "$(x $PC)" -'
clean

############################################################ rm
S=rm
MA=$($G run -d alpine sleep 300); $G stop -t 1 $MA >/dev/null 2>&1
t M01 $S "STOPPED 컨테이너 rm"                        0 '' '$G rm $MA'
t M02 $S "rm 후 레코드/잠금/번들/runc 컨테이너 없음"  0 '' 'gone $MA'
MB=$($G create alpine sleep 300)
t M03 $S "CREATED 컨테이너 rm"                        0 '' '$G rm $MB && gone $MB'
MC=$($G run -d alpine sleep 300); MC_PID=$(cpid $MC)
t M04 $S "RUNNING 컨테이너는 -f 없이 rm 불가"         nz 'running' '$G rm $MC'
t M05 $S "거부된 rm 은 컨테이너를 건드리지 않음"      0 '' 'eq "$(obs $MC)" RUNNING && kill -0 $MC_PID'
t M06 $S "rm -f: 실행 중인 컨테이너 강제 삭제"        0 '' '$G rm -f $MC'
t M07 $S "rm -f 후 흔적 없음, 프로세스도 종료됨"      0 '' 'gone $MC && ! kill -0 $MC_PID 2>/dev/null'
MD=$($G run -d alpine sleep 300); MD_PID=$(cpid $MD)
t M08 $S "rm --force"                                 0 '' '$G rm --force $MD && gone $MD && ! kill -0 $MD_PID 2>/dev/null'
ME=$($G create alpine sleep 300); MF=$($G create alpine sleep 300); MG=$($G create alpine sleep 300)
t M09 $S "여러 컨테이너를 한 번에 rm"                 0 '' '$G rm $ME $MF $MG && gone $ME && gone $MF && gone $MG'
MH=$($G create --name m-named alpine sleep 300)
t M10 $S "rm <이름>"                                  0 '' '$G rm m-named && gone $MH'
t M11 $S "삭제한 이름은 다시 사용할 수 있음"          0 '^[0-9a-f]{12}$' '$G create --name m-named alpine sleep 300'
MI=$(last)
t M12 $S "rm <ID 접두어 6자>"                         0 '' '$G rm ${MI:0:6} && gone $MI'
t M13 $S "존재하지 않는 컨테이너는 실패"              nz 'not found' '$G rm no-such-container'
t M14 $S "인자 없으면 실패"                           nz '' '$G rm'
MJ=$($G create alpine sleep 300); MK=$($G create alpine sleep 300)
t M15 $S "여러 개 중 하나가 없으면 그 지점에서 중단"  nz 'not found' '$G rm $MJ no-such-container $MK'
t M16 $S "중단 전 대상은 삭제됨, 이후 대상은 그대로"  0 '' 'gone $MJ && eq "$(obs $MK)" CREATED'
ML=$($G run -d alpine sleep 300); $G stop -t 1 $ML >/dev/null 2>&1
t M17 $S "rm -f 로 STOPPED 컨테이너 삭제"             0 '' '$G rm -f $ML && gone $ML'
# 유령 RUNNING: 저장은 RUNNING 인데 runc 가 컨테이너를 모르는 상태 (재부팅으로 /run/runc 가 비워진 경우와 같음)
# 살아 있는 shim은 컨테이너가 끝나면 STOPPED를 기록하므로, 재부팅 때처럼 shim을 먼저 죽인다
MM=$($G run -d alpine sleep 300); kill -KILL $(shimof $MM); runc delete -f $MM >/dev/null 2>&1
t M18 $S "유령 RUNNING: ps -a 에 STOPPED 로 표시, ps 에는 없음" 0 '' 'eq "$(st $MM)" RUNNING && eq "$(obs $MM)" STOPPED && ! $G ps -q | grep -q $MM'
t M19 $S "유령 RUNNING: -f 없이 rm 가능"              0 '' '$G rm $MM && gone $MM'
$G rm $MK >/dev/null 2>&1
t M20 $S "모두 삭제한 뒤 저장소/번들/runc/shim 에 남은 것 없음" 0 '' 'eq "$(ls $ROOT/state | wc -l)" 0 && eq "$(ls $ROOT/containers | wc -l)" 0 && eq "$(runc list -q | wc -l)" 0 && eq "$(nshim)" 0'
clean

############################################################ shim (gocker가 끝난 뒤 백그라운드 컨테이너를 맡는 프로세스)
S=shim
t H01 $S "run -d: 스스로 끝난 컨테이너의 종료 코드 기록" 0 '' "id=\$(\$G run -d alpine sh -c 'sleep 0.3; exit 7') && waitec \$id && eq \"\$(ec \$id)\" 7 && eq \"\$(st \$id)\" STOPPED"
t H02 $S "create + start: 종료 코드 기록"              0 '' "id=\$(\$G create alpine sh -c 'exit 5') && \$G start \$id && waitec \$id && eq \"\$(ec \$id)\" 5"
t H03 $S "시그널로 죽은 컨테이너는 128+시그널 번호"     0 '' 'id=$($G run -d alpine sleep 300) && kill -KILL $(cpid $id) && waitec $id && eq "$(ec $id)" 137'
t H04 $S "시작/종료 시각 기록 (약 1초 차이)"            0 '' 'id=$($G run -d alpine sleep 1) && waitec $id && d=$(jq -r "[.startedAt,.finishedAt] | map(sub(\"\\\\..*Z\"; \"Z\") | fromdate) | .[1]-.[0]" $ROOT/state/$id.json) && echo "diff=$d" && [ "$d" -ge 1 ] && [ "$d" -le 2 ]'
t H05 $S "stop 직후 종료 코드를 읽을 수 있음 (20번, 4개씩 동시에)" 0 '' 'par 20 stop43'
HA=$($G run -d alpine sleep 300)
t H06 $S "shim 하나가 컨테이너의 부모이고, 새 세션에서 실행됨" 0 '' 'p=$(shimof $HA) && eq "$(echo "$p" | wc -l)" 1 && eq "$(ps -o ppid= -p $(cpid $HA) | tr -d " ")" $p && eq "$(ps -o sid= -p $p | tr -d " ")" $p && eq "$(ps -o ppid= -p $p | tr -d " ")" 1'
t H07 $S "shim은 gocker의 작업 디렉터리와 출력을 붙잡지 않음" 0 '' 'p=$(shimof $HA) && eq "$(readlink /proc/$p/cwd)" / && eq "$(readlink /proc/$p/fd/0)" /dev/null && eq "$(readlink /proc/$p/fd/1)" $ROOT/containers/$HA/shim.log && eq "$(cat $ROOT/containers/$HA/shim.log)" ""'
t H08 $S "shim은 SIGHUP에 죽지 않음"                    0 '' 'p=$(shimof $HA) && kill -HUP $p && sleep 0.3 && eq "$(shimof $HA)" $p && eq "$(obs $HA)" RUNNING'
t H09 $S "컨테이너가 끝나면 shim도 끝남"                0 '' '$G stop -t 1 $HA && ! shimof $HA'
t H10 $S "rm -f 가 반환하면 shim도 없음 (20번, 4개씩 동시에)" 0 '' 'par 20 rmgone'
t H11 $S "시작하지 않은 컨테이너도 shim이 맡고, rm 하면 끝남" 0 '' 'id=$($G create alpine sleep 300) && shimof $id && $G rm $id && gone $id'
t H12 $S "터미널이 닫혀도 백그라운드 컨테이너는 계속 실행" 0 '' 'script -qec "$G run -d --name h-tty alpine sleep 300" /dev/null >/dev/null && sleep 0.5 && id=$(idof h-tty) && eq "$(obs $id)" RUNNING && shimof $id && $G stop -t 1 $id && eq "$(ec $id)" 137'
t H13 $S "shim에 SIGTERM → 컨테이너가 정리하고 종료 코드 기록" 0 'TRAP-TERM' 'id=$($G run -d alpine sh -c "$TRAPCMD") && sleep 0.5 && kill -TERM $(shimof $id) && waitec $id && clog $id && eq "$(ec $id)" 43 && sleep 0.2 && ! shimof $id'
t H21 $S "systemd가 shim의 cgroup을 정리해도 컨테이너가 스스로 정리하고 끝남 (20번)" 0 '' 'par 20 scope43'
t H14 $S "shim이 강제로 죽어도 컨테이너는 실행되고 stop, rm 가능" 0 '' 'id=$($G run -d alpine sleep 300) && kill -KILL $(shimof $id) && sleep 0.3 && eq "$(obs $id)" RUNNING && $G stop -t 1 $id && eq "$(st $id)" STOPPED && eq "$(ec $id)" none && $G rm $id && gone $id'
t H22 $S "메모리가 부족해도 커널이 shim을 고르지 않고, 컨테이너에는 이어지지 않음" 0 '' 'id=$($G run -d alpine sleep 300) && eq "$(cat /proc/$(shimof $id)/oom_score_adj)" -999 && eq "$(cat /proc/$(cpid $id)/oom_score_adj)" 0'
t H15 $S "만들지 못한 컨테이너는 shim을 남기지 않음"     0 '' 's=$(snap); ! $G run -d alpine /no/such/binary && ! $G create alpine /no/such/binary && eq "$(snap)" "$s"'
t H16 $S "셸이 잡고 있던 잠금 파일이 shim에 넘어가지 않음" 0 '' 'f=$OUT/h16.lock; exec 9>$f; flock 9; id=$($G run -d alpine sleep 300); exec 9>&-; flock -n $f true && $G rm -f $id'
t H17 $S "shim 명령을 직접 실행하면 거부"               nz 'cannot be run directly' '$G shim $HA'
# runc create 가 오래 걸리는 상황: 앞에서 잠시 멈추는 가짜 runc 를 PATH 앞에 둔다
mkdir -p "$OUT/slowbin"; REAL_RUNC=$(command -v runc)
printf '#!/bin/sh\n[ "$3" = create ] && sleep 2\nexec %s "$@"\n' "$REAL_RUNC" > "$OUT/slowbin/runc"; chmod +x "$OUT/slowbin/runc"
SNAP=$(snap)
t H18 $S "생성 도중 SIGINT → 곧바로 실패하고 흔적 없음"  0 '' 's=$(date +%s%N); PATH=$OUT/slowbin:$PATH timeout -s INT 1 $G create --name h-int alpine sleep 300; e=$(( ($(date +%s%N)-s)/1000000 )); echo "${e}ms"; [ $e -lt 1900 ] && sleep 2 && eq "$(snap)" "$SNAP" && eq "$(idof h-int)" ""'
t H19 $S "생성 도중 gocker가 강제로 죽으면 rm으로 정리할 수 있는 레코드만 남음" 0 '' 'PATH=$OUT/slowbin:$PATH timeout -s KILL 1 $G create --name h-kill alpine sleep 300; sleep 2; id=$(idof h-kill) && ! shimof $id && ! runc state $id 2>/dev/null && $G rm $id && gone $id && eq "$(snap)" "$SNAP"'
clean
t H20 $S "남은 shim 없음"                                0 '' 'eq "$(nshim)" 0'

############################################################ 백그라운드 컨테이너의 가상 터미널 (shim이 유지하고 출력을 container.log로 옮긴다)
S=터미널
t V01 $S "run -d -t: 표준 입출력이 모두 터미널, 출력과 종료 코드 기록" 0 '' 'id=$($G run -d -t alpine sh -c "[ -t 0 ] && [ -t 1 ] && [ -t 2 ] && echo IS_TTY; exit 5") && waitec $id && eq "$(tlog $id)" IS_TTY && eq "$(ec $id)" 5'
t V02 $S "create -t 후 시간이 지나서 start"              0 '' 'id=$($G create -t alpine sh -c "echo late; exit 6") && sleep 1.5 && $G start $id && waitec $id && eq "$(tlog $id)" late && eq "$(ec $id)" 6'
t V03 $S "입력을 기다리는 셸이 계속 실행되고, stop 하면 종료 코드 기록" 0 '' 'id=$($G run -d -t alpine sh) && sleep 1 && eq "$(obs $id)" RUNNING && $G stop -t 1 $id && eq "$(ec $id)" 137 && ! shimof $id'
t V04 $S "큰 출력에도 멈추지 않고 모두 기록 (20만 줄)"   0 '' 'id=$($G run -d -t alpine seq 1 200000) && waitec $id && tlog $id | cmp - <(seq 1 200000)'
t V05 $S "종료 코드가 보이면 로그도 완성되어 있음 (20번, 4개씩 동시에)" 0 '' 'par 20 ttylog'
t V06 $S "터미널을 모두 닫았다가 다시 열어도 멈추지 않음" 0 '' 'id=$($G run -d -t alpine sh -c "exec <&- >&- 2>&-; sleep 0.5; seq 1 20000 >/dev/console; exit 5") && waitec $id && eq "$(ec $id)" 5 && tlog $id | cmp - <(seq 1 20000)'
t V07 $S "stop: 컨테이너가 스스로 정리하고 끝남"         0 'TRAP-TERM' 'id=$($G run -d -t alpine sh -c "$TRAPCMD") && sleep 0.5 && $G stop $id && eq "$(ec $id)" 43 && clog $id'
t V08 $S "shim에 SIGTERM → 컨테이너가 정리하고 종료 코드 기록" 0 'TRAP-TERM' 'id=$($G run -d -t alpine sh -c "$TRAPCMD") && sleep 0.5 && kill -TERM $(shimof $id) && waitec $id && eq "$(ec $id)" 43 && clog $id'
t V09 $S "rm -f 가 반환하면 흔적 없음 (20번, 4개씩 동시에)" 0 '' 'par 20 rmtty'
t V10 $S "시작하지 않은 create -t 컨테이너 rm"           0 '' 'id=$($G create -t alpine sh) && shimof $id && $G rm $id && gone $id'
t V11 $S "shim이 연 터미널과 소켓(attach)은 하나씩이고 콘솔 소켓은 닫혀 있음" 0 '' 'id=$($G run -d -t alpine sleep 300) && fds=$(ls -l /proc/$(shimof $id)/fd) && echo "$fds" && eq "$(echo "$fds" | grep -c ptmx)" 1 && eq "$(echo "$fds" | grep -c socket:)" 1 && eq "$(ls /tmp/gocker-console-* 2>/dev/null | wc -l)" 0'
t V12 $S "shim이 강제로 죽으면 터미널이 끊겨 셸은 끝남"  0 '' 'id=$($G run -d -t alpine sh) && sleep 0.5 && kill -KILL $(shimof $id) && sleep 0.5 && eq "$(obs $id)" STOPPED && eq "$(ec $id)" none && $G rm $id && gone $id'
t V13 $S "shim이 강제로 죽어도 SIGHUP을 처리하지 않는 프로그램은 계속 실행, stop, rm 가능" 0 '' 'id=$($G run -d -t alpine sleep 300) && kill -KILL $(shimof $id) && sleep 0.5 && eq "$(obs $id)" RUNNING && $G stop -t 1 $id && eq "$(st $id)" STOPPED && $G rm $id && gone $id'
t V14 $S "로그를 쓸 디스크가 가득 차도 컨테이너는 멈추지 않음" 0 '' 'unshare -m bash -c ". $H; fulldisk"'
clean
t V15 $S "남은 shim 없음"                                0 '' 'eq "$(nshim)" 0'

############################################################ 자동 삭제 (run -d --rm. 컨테이너가 끝나면 shim이 지운다)
S=자동삭제
t A01 $S "곧바로 끝나는 컨테이너도 지워짐 (20번, 4개씩 동시에)" 0 '' 'par 20 autorm'
t A02 $S "stop이 반환하면 이미 지워져 있음 (12번, 4개씩 동시에)" 0 '' 'par 12 autostop'
t A03 $S "rm -f 도 됨 (20번, 4개씩 동시에)"              0 '' 'par 20 autokill'
t A04 $S "지워진 뒤 같은 이름을 다시 쓸 수 있음"          0 '' 'id=$($G run -d --rm --name a-name alpine true) && waitgone $id && $G create --name a-name alpine'
t A05 $S "-d -t --rm"                                     0 '' 'id=$($G run -d -t --rm alpine sh -c "echo x; sleep 0.3") && waitgone $id'
SNAP=$(snap)
t A06 $S "시작하지 못하면 흔적 없음"                     0 '' '! $G run -d --rm alpine /no/such/binary && eq "$(snap)" "$SNAP"'
t A07 $S "shim이 강제로 죽으면 지워지지 않고, rm으로 지울 수 있음" 0 '' 'id=$($G run -d --rm alpine sleep 1) && kill -KILL $(shimof $id) && sleep 1.5 && eq "$(obs $id)" STOPPED && $G rm $id && gone $id'
t A08 $S "systemd가 shim의 cgroup을 정리해도 끝까지 지움 (12번)" 0 '' 'par 12 autoscope'
t A09 $S "포그라운드 run --rm 도 stop이 반환하면 이미 지워져 있음 (12번, 4개씩 동시에)" 0 '' 'par 12 fgautostop'
t A10 $S "포그라운드 run --rm 도 다른 터미널에서 rm -f 됨 (12번, 4개씩 동시에)" 0 '' 'par 12 fgautokill'
clean

############################################################ logs
S=logs
LA=$($G run -d --name l-both alpine sh -c 'echo out-1; echo err-1 >&2; sleep 1; echo out-2'); waitec $LA
t L01 $S "표준 출력과 표준 에러를 나눠서 표시"           0 '' 'eq "$($G logs $LA 2>/dev/null | xargs)" "out-1 out-2" && eq "$($G logs $LA 2>&1 >/dev/null)" err-1'
t L02 $S "logs -t: 줄마다 UTC 시각. 1초 간격이 그대로 보임" 0 '^20[0-9-]{8}T[0-9:]{8}[.][0-9]{9}Z out-1$' '$G logs -t $LA; a=$($G logs -t $LA 2>/dev/null | sed -n 1p | cut -d" " -f1); b=$($G logs -t $LA 2>/dev/null | sed -n 2p | cut -d" " -f1); d=$(( ($(date -d $b +%s%N) - $(date -d $a +%s%N)) / 1000000 )); echo "diff=${d}ms"; [ $d -ge 1000 ] && [ $d -lt 1300 ]'
t L03 $S "logs <이름>, <ID 접두어>, --timestamps"         0 '' 'eq "$($G logs l-both 2>/dev/null | wc -l)" 2 && eq "$($G logs --timestamps ${LA:0:6} 2>/dev/null | wc -l)" 2'
t L04 $S "저장 형식은 CRI 로그 형식"                      0 '' 'f=$ROOT/containers/$LA/container.log; cat $f; eq "$(grep -cE "^[0-9-]{10}T[0-9:]{8}[.][0-9]{9}Z (stdout|stderr) F (out|err)-[12]$" $f)" 3'
t L05 $S "logs -f: 이미 끝난 컨테이너면 바로 반환"        0 'out-2' 'timeout 2 $G logs -f $LA'
t L06 $S "logs -f: 끝날 때까지 이어서 표시하고 반환"      0 '^5$' 'id=$($G run -d alpine sh -c "for i in 1 2 3 4 5; do echo \$i; sleep 0.3; done") && $G logs -f $id'
durchk L07 $S "logs -f 는 컨테이너가 끝난 뒤 바로 반환 (실행 1.5초)" 1500 3000
t L08 $S "logs -f: 새 출력이 0.5초 안에 보임"             0 '^[0-9]+ms$' 'id=$($G run -d alpine sh -c "sleep 1; cat /proc/uptime; sleep 1"); $G logs -f $id | { read -r a _; read -r b _ </proc/uptime; d=$(echo "$a $b" | awk "{printf \"%d\", (\$2-\$1)*1000}"); echo "${d}ms"; [ "$d" -lt 500 ]; }'
t L09 $S "logs -f 중 Ctrl+C: 조용히 끝나고 컨테이너는 계속 실행" 0 '!context|gocker:' 'id=$($G run -d alpine sleep 300) && timeout --preserve-status -s INT 1 $G logs -f $id && eq "$(obs $id)" RUNNING'
t L10 $S "logs -f 중 rm -f 하면 끝남"                     0 '^started$' 'id=$($G run -d alpine sh -c "echo started; sleep 300"); (sleep 0.7; $G rm -f $id >/dev/null) & timeout 5 $G logs -f $id'
t L11 $S "logs -f 로 --rm 컨테이너의 마지막 출력까지 보임" 0 '^bye$' 'id=$($G run -d --rm alpine sh -c "sleep 0.7; echo bye") && $G logs -f $id && waitgone $id'
t L12 $S "줄바꿈 없는 출력(셸 프롬프트)도 바로 보임"      0 '^/ # ' 'id=$($G run -d -t alpine sh) && sleep 0.5 && $G logs $id'
t L13 $S "큰 출력을 모두 기록 (20만 줄)"                  0 '' 'id=$($G run -d alpine seq 1 200000) && waitec $id && $G logs $id | cmp - <(seq 1 200000)'
t L14 $S "종료 코드가 보이면 로그도 완성되어 있음 (20번, 4개씩 동시에)" 0 '' 'par 20 pipelog'
t L15 $S "바이너리 출력도 그대로 되돌림 (1MB)"            0 '' 'id=$($G run -d alpine sh -c "head -c 1000000 /dev/urandom >/r; md5sum </r >&2; cat /r") && waitec $id && eq "$($G logs $id 2>/dev/null | md5sum)" "$($G logs $id 2>&1 >/dev/null)"'
t L16 $S "/dev/stdout 을 다시 열어 써도 앞의 로그가 남음" 0 '' 'id=$($G run -d alpine sh -c "echo first; echo second >/dev/stdout; echo third") && waitec $id && eq "$($G logs $id | xargs)" "first second third"'
t L17 $S "logs | head"                                    0 '^1$' 'id=$($G run -d alpine seq 1 200000) && waitec $id && $G logs $id | head -n 1'
t L18 $S "포그라운드 컨테이너는 로그가 없다고 알림"       nz '포그라운드' '$G run --name l-fg alpine true && $G logs l-fg'
t L19 $S "없는 컨테이너, 삭제한 컨테이너는 실패"          0 '' '! $G logs no-such-container && $G rm -f $LA && ! $G logs $LA'
t L20 $S "인자가 없거나 둘이면 실패"                      0 '' '! $G logs && ! $G logs a b'
t L21 $S "logs -h"                                        0 'Usage: gocker logs' '$G logs -h'
t L22 $S "이 형식을 정하기 전 버전이 남긴 로그도 보임"    0 '' 'id=$($G create alpine true) && printf "old log\n" > $ROOT/containers/$id/container.log && eq "$($G logs $id)" "old log" && eq "$($G logs -t $id)" "old log"'
clean

############################################################ attach (실행 중인 백그라운드 컨테이너에 붙기)
S=attach
BA=$($G run -d -t --name b-sh alpine sh)
t B01 $S "-t 컨테이너: 입력과 출력, 터미널 크기가 전달됨. Ctrl+P Ctrl+Q로 빠져나와도 계속 실행" 0 '^n-42$' 'term "$G attach b-sh" "stty size\r" "echo n-\$((6*7))\r" "$DETACH" | tee $OUT/b01 && grep -q "^30 100$" $OUT/b01 && grep -q "계속 실행 중" $OUT/b01 && eq "$(obs $BA)" RUNNING'
t B02 $S "같은 크기로 다시 붙어도 프롬프트가 바로 보임"  0 '^.?/ # ' 'term "$G attach $BA" "$DETACH"'
t B03 $S "Ctrl+C는 컨테이너에 전달됨"                    0 '^after-int$' 'term "$G attach b-sh" "sleep 100\r" "\003" "echo after-\$(echo int)\r" "$DETACH"'
t B04 $S "붙어 있는 동안 창 크기를 바꾸면 따라감"        0 '^40 120$' 'term "$G attach b-sh" @120x40 "stty size\r" "$DETACH"'
t B05 $S "Ctrl+P 뒤에 다른 키를 누르면 둘 다 전달됨"     0 '^10 78$' 'term "$G attach b-sh" "stty raw -echo; head -c 2 | od -An -tx1 | xargs; stty sane\r" "\020" "x" "$DETACH"'
t B06 $S "빠져나온 뒤 사용자의 터미널이 원래대로 돌아옴" 0 '' 'term "stty -a >$OUT/b06.a; $G attach b-sh; stty -a >$OUT/b06.b" "$DETACH"; cmp $OUT/b06.a $OUT/b06.b'
t B07 $S "두 명이 동시에 붙으면 같은 출력을 봄"          0 '' 'term "$G attach b-sh" "" "" "" "" "$DETACH" >$OUT/b07 & term "$G attach b-sh" "" "echo typed-by-\$(echo one)\r" "$DETACH" >/dev/null; wait; cat $OUT/b07; grep -q "^typed-by-one$" $OUT/b07'
t B08 $S "셸을 끝내면 attach도 그 종료 코드로 끝남"      7 '' 'term "$G attach b-sh" "exit 7\r"'
t B09 $S "그때 종료 코드가 기록되어 있음"                0 '' 'eq "$(ec $BA)" 7'
t B10 $S "-t 없는 컨테이너: 출력을 출처별로 보여 주고 그 종료 코드로 끝남" 0 '' 'id=$($G run -d alpine sh -c "sleep 0.7; echo out; echo err >&2; exit 4") && { $G attach $id >$OUT/b10.o 2>$OUT/b10.e; eq "$?" 4; } && eq "$(cat $OUT/b10.o)" out && eq "$(cat $OUT/b10.e)" err'
t B11 $S "-t 없는 컨테이너: Ctrl+C로 빠져나와도 계속 실행" 0 '계속 실행 중' 'id=$($G run -d alpine sleep 300) && timeout --preserve-status -s INT 1 $G attach $id && eq "$(obs $id)" RUNNING'
t B12 $S "gocker attach가 SIGTERM, SIGHUP, SIGKILL로 끝나도 컨테이너는 계속 실행" 0 '' 'id=$($G run -d -t alpine sleep 300) && for s in TERM HUP KILL; do timeout --preserve-status -s $s 0.5 $G attach $id; done; eq "$(obs $id)" RUNNING && shimof $id'
t B13 $S "attach | head: 터미널을 되돌리고, 컨테이너는 계속 실행" 0 '^y$' 'id=$($G run -d -t alpine sh -c "while :; do echo y; sleep 0.05; done") && term "stty -a >$OUT/b13.a; $G attach $id | head -n 1; stty -a >$OUT/b13.b"; cmp $OUT/b13.a $OUT/b13.b && eq "$(obs $id)" RUNNING'
t B14 $S "붙어 있는 동안 stop: 마지막 출력과 종료 코드를 받음" 43 'TRAP-TERM' 'id=$($G run -d alpine sh -c "$TRAPCMD") && { (sleep 0.7; $G stop $id >/dev/null) & timeout 10 $G attach $id; }'
t B15 $S "붙어 있는 동안 rm -f 하면 끝남 (137)"           137 '' 'id=$($G run -d -t alpine sleep 300) && { (sleep 0.7; $G rm -f $id >/dev/null) & timeout 10 $G attach $id; }'
t B16 $S "--rm 컨테이너: attach가 끝나면 이미 지워져 있음 (20번, 4개씩 동시에)" 0 '' 'par 20 autoattach'
t B17 $S "컨테이너가 끝나는 순간에 붙어도 멈추지 않음 (30번, 4개씩 동시에)" 0 '' 'seq 30 | xargs -P 4 -I{} bash -c ". $H; endattach \$(({} % 10))"'
t B18 $S "출력을 받지 않는 사람이 있어도 컨테이너는 3초까지만 멈추고, 그 사람만 끊김" 0 '연결이 끊겼습니다' 'id=$($G run -d alpine sh -c "sleep 0.5; seq 1 200000") && { $G attach $id >/dev/null 2>$OUT/b18.err & p=$!; sleep 0.2; kill -STOP $p; $G attach $id | tail -n 1 >$OUT/b18.ok; g=$(gap $id); echo "gap=$g"; kill -CONT $p; wait $p; eq $? 1; } && cat $OUT/b18.err && eq "$(cat $OUT/b18.ok)" 200000 && awk "BEGIN{exit !($g < 4)}"'
t B19 $S "입력을 읽지 않는 컨테이너에 크게 붙여넣어도 빠져나올 수 있음" 0 '계속 실행 중' 'id=$($G run -d -t alpine sleep 300) && { sleep 0.5; yes xxxxxxxxxxxxxxxxxxxx | head -c 500000; printf "$DETACH"; sleep 2; } | timeout 10 script -qec "$G attach $id" /dev/null | tail -c 200; eq "$(obs $id)" RUNNING'
t B20 $S "파일로 준 큰 입력도 그대로 전달됨 (1MB)"       0 '' 'head -c 1000000 /dev/urandom | base64 -w 0 | head -c 1000000 >$OUT/b20; id=$($G run -d -t alpine sh -c "stty raw -echo; head -c 1000000 | md5sum") && sleep 0.5 && $G attach $id <$OUT/b20 | grep -q "$(md5sum <$OUT/b20)"'
t B21 $S "shim이 강제로 죽으면 끊긴 것을 알리고 실패"    1 '연결이 끊겼습니다' 'id=$($G run -d -t alpine sleep 300) && { (sleep 0.7; kill -KILL $(shimof $id)) & timeout 10 $G attach $id; }'
t B22 $S "그 컨테이너에는 다시 붙을 수 없다고 알림"      nz '붙을 수 없습니다' 'id=$($G run -d alpine sleep 300) && kill -KILL $(shimof $id) && sleep 0.2; $G attach $id'
t B23 $S "포그라운드로 실행 중인 컨테이너는 거부"         0 '포그라운드' '$G run --name b-fg alpine sleep 300 & until [ "$(obs "$(idof b-fg)")" = RUNNING ]; do sleep 0.05; done; ! $G attach b-fg && $G stop -t 1 b-fg'
t B24 $S "시작하지 않은 컨테이너, 끝난 컨테이너는 거부"   0 '실행 중이 아닙니다' 'id=$($G create -t alpine sh) && ! $G attach $id && ! $G attach b-sh'
t B25 $S "없는 컨테이너, 인자가 없거나 둘이면 실패"       0 '' '! $G attach no-such-container && ! $G attach && ! $G attach a b'
t B26 $S "attach -h"                                      0 'Usage: gocker attach' '$G attach -h'
t B27 $S "소켓에는 root만 접속할 수 있음"                 0 '' 'id=$($G run -d alpine sleep 300) && eq "$(stat -c "%a %U" $ROOT/containers/$id/attach.sock)" "600 root"'
t B28 $S "출력을 받지 않는 사람이 있어도 stop이 성공하고 종료 코드가 기록됨" 0 '' 'id=$($G run -d alpine sh -c "trap \"seq 1 100000; exit 43\" TERM; while :; do sleep 0.05; done") && { $G attach $id >/dev/null 2>&1 & p=$!; sleep 0.5; kill -STOP $p; $G stop $id; rc=$?; kill -KILL $p; eq $rc 0; } && eq "$(ec $id)" 43 && $G logs $id | tail -n 1 | grep -qx 100000'
t B30 $S "붙지 못하면 미리 쳐 둔 다음 명령을 가져가지 않음" 0 'next-42$' 'id=$($G create -t alpine sh) && printf "%s\n" "$G attach $id" "echo next-\$((40+2))" exit | timeout 10 script -qec "bash --norc --noediting" /dev/null | tr -d "\r"'
clean
t B29 $S "남은 shim 없음"                                 0 '' 'eq "$(nshim)" 0'

############################################################ 이미지 (레지스트리와 로컬 저장소. containerd를 쓰지 않는다)
S=이미지
TMO=180 t D02 $S "pull docker.io/library/alpine:latest" 0 '다운로드 완료|이미 최신' '$G pull docker.io/library/alpine:latest'
TMO=180 t D03 $S "pull alpine:latest (짧은 이름)"      0 '이미 최신입니다' '$G pull alpine:latest'
TMO=180 t D04 $S "pull --platform=linux/amd64"         0 '' '$G pull --platform=linux/amd64 docker.io/library/busybox:latest'
TMO=180 t D05 $S "pull 다른 레지스트리 (quay.io)"      0 '' '$G pull quay.io/prometheus/busybox:latest'
TMO=180 t D06 $S "pull --platform=linux/arm64"         0 'linux/arm64' '$G pull --platform=linux/arm64 quay.io/prometheus/busybox:latest'
t D07 $S "pull: 이미지 미지정은 실패"                 nz '' '$G pull'
t D08 $S "pull: 이미지 두 개는 실패"                  nz '' '$G pull docker.io/library/alpine:latest docker.io/library/busybox:latest'
TMO=120 t D09 $S "pull: 존재하지 않는 이미지는 실패"   nz '비공개 이미지' '$G pull docker.io/library/gocker-no-such-image-xyz:latest'
t D10 $S "pull -h"                                    0 'Usage: gocker pull' '$G pull -h'
t D11 $S "images"                                     0 'alpine' '$G images'
t D12 $S "images --name library/busybox (필터)"       0 '' 'out=$($G images --name library/busybox); echo "$out"; echo "$out" | grep -q busybox && ! echo "$out" | grep -q alpine'
t D13 $S "images --platform=linux/amd64"              0 '' 'out=$($G images --platform=linux/amd64); echo "$out"; echo "$out" | grep -q alpine && ! echo "$out" | grep -q quay.io'
t D14 $S "images: 호스트와 다른 플랫폼은 불일치로 표시" 0 '불일치.*linux/arm64' '$G images --name quay.io'
t D15 $S "images: 추가 인자는 실패"                   nz '' '$G images extra'
t D16 $S "images -h"                                  0 'Usage: gocker images' '$G images -h'
t D17 $S "rmi 이름으로 삭제"                          0 '' '$G rmi quay.io/prometheus/busybox && ! $G images | grep -q quay.io'
t D18 $S "rmi 이미지 ID로 삭제"                       0 '' '$G rmi $($G images --name library/busybox | awk "NR==2{print \$2}") && ! $G images | grep -q busybox'
t D19 $S "rmi: 없는 이미지는 실패"                    nz 'image not found' '$G rmi gocker-no-such-image-xyz'
t D34 $S "rmi: 이미지 미지정은 실패"                  nz '' '$G rmi'
t D35 $S "rmi -h"                                     0 'Usage: gocker rmi' '$G rmi -h'
t D36 $S "pull --ns, --snapshotter 는 없는 플래그"    0 '' '! $G pull --ns x alpine && ! $G pull --snapshotter overlayfs alpine'

############################################################ containerd 를 쓰는 명령 (성공/실패만 기록)
S=containerd
t D01 $S "version"                                    0 'containerd version' '$G version'

# exec 대상: gocker run 은 runc 컨테이너를 만들기 때문에, containerd 컨테이너는 ctr 로 직접 만든다 (이미지도 ctr 로 따로 받는다)
TMO=180 t D20 $S "(준비) ctr 로 containerd 컨테이너 실행" 0 '' 'ctr -n default images pull docker.io/library/alpine:latest >/dev/null && ctr -n default run -d docker.io/library/alpine:latest $CTR sleep 3000 && ctr -n default task ls'
EXEC_READY=$RC
if [ "$EXEC_READY" -eq 0 ]; then
  t D21 $S "exec: 명령 실행"                           0 '^exec-ok$' '$G exec $CTR echo exec-ok'
  t D22 $S "exec: 종료 코드 전파 (exit 5)"             5 '' "\$G exec $CTR sh -c 'exit 5'"
  t D23 $S "exec -t"                                   0 'IS_TTY' "script -qec \"\$G exec -t $CTR sh -c '[ -t 1 ] && echo IS_TTY || echo NO_TTY'\" /dev/null"
  TMO=15 t D24 $S "exec -i"                                   0 '^piped$' 'echo piped | $G exec -i $CTR cat'
  t D25 $S "exec -it"                                  6 'in-5-exec' "printf 'echo in-\$((2+3))-exec\\nexit 6\\n' | script -qec \"\$G exec -it $CTR sh\" /dev/null"
  t D26 $S "exec -d (백그라운드 실행)"                 0 '' '$G exec -d $CTR touch /tmp/exec-d-marker && sleep 1 && $G exec $CTR ls /tmp/exec-d-marker'
  t D27 $S "exec: 존재하지 않는 컨테이너는 실패"       nz '' '$G exec no-such-container echo x'
else
  for n in 21 22 23 24 25 26 27; do blocked "D$n" $S "exec 테스트 $n" "gocker exec $CTR ..." "D20 (containerd 컨테이너 준비) 실패로 실행하지 못함"; done
fi
TMO=180 t D28 $S "(준비) ctr 로 다른 네임스페이스에 컨테이너 실행" 0 '' 'ctr -n $CTR_NS images pull docker.io/library/alpine:latest >/dev/null && ctr -n $CTR_NS run -d docker.io/library/alpine:latest $CTR sleep 3000'
if [ "$RC" -eq 0 ]; then
  t D29 $S "exec --ns (다른 네임스페이스)"                     0 '^ns-ok$' '$G exec --ns $CTR_NS $CTR echo ns-ok'
else
  blocked D29 $S "exec --ns (다른 네임스페이스)" "gocker exec --ns $CTR_NS $CTR echo ns-ok" "D28 (containerd 컨테이너 준비) 실패로 실행하지 못함"
fi
t D30 $S "exec: 인자 없으면 실패"                     nz '' '$G exec'
t D31 $S "exec: 명령 없이 컨테이너만 주면 실패"       nz '' '$G exec $CTR'
t D32 $S "exec -h"                                    0 'Usage: gocker exec' '$G exec -h'
XR=$($G run -d --name x-runc alpine sleep 300)
t D33 $S "[관찰] gocker run 으로 만든 컨테이너에 exec" any '' '$G exec x-runc echo hi; echo "rc=$?"'
clean
clean_containerd

############################################################ containerd 없이 lifecycle 동작 (Phase 2 완료 조건)
S=독립성
systemctl stop containerd >/dev/null 2>&1
t X01 $S "(준비) containerd 중지됨"                   0 '' '! systemctl is-active --quiet containerd'
t X02 $S "containerd 없이 run --rm"                   0 '^no-ctd$' '$G run --rm alpine echo no-ctd'
t X03 $S "containerd 없이 create → start → ps → stop → rm" 0 '' 'id=$($G create alpine sleep 300) && $G start $id && $G ps -q | grep -q $id && $G stop -t 1 $id && $G rm $id && gone $id'
t X04 $S "containerd 없이 version (gocker 버전은 출력)" 0 'gocker version' '$G version'
TMO=180 t X05 $S "containerd 없이 rmi → pull → images"  0 'library/alpine' '$G rmi alpine >/dev/null; $G pull alpine >/dev/null && $G images'
restore_containerd
clean

echo
echo "=== summary"
awk -F'\t' '{c[$8]++} END{for (k in c) printf "%s=%d ", k, c[k]; print ""}' "$RES"
echo "results: $RES"
