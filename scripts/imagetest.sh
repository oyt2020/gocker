#!/usr/bin/env bash
# 공개 레지스트리의 실제 이미지를 이름으로 실행해 확인한다.
# 사용법: go build -o gocker . && sudo bash scripts/imagetest.sh
# 필요한 것: root, runc, jq, curl, nsenter, 네트워크. containerd는 필요 없다.
# 처음에는 이미지 약 2.1GB를 내려받는다. 받은 이미지는 지우지 않으므로 다시 실행하면 빠르다.
# 이름이 it- 로 시작하는 컨테이너만 만들고 지운다. 다른 컨테이너는 건드리지 않는다.
set -u
cd "$(dirname "$0")/.." || exit 1

G="${GOCKER:-./gocker}"
ROOT=/var/lib/gocker
OUT=$(mktemp -d)
JOBS="${JOBS:-2}"         # 동시에 실행할 테스트 수
READY_TIMEOUT="${READY_TIMEOUT:-90}"
trap 'rm -rf "$OUT"' EXIT

ms() { echo $(( $(date +%s%N) / 1000000 )); }
result() { printf '%s\t%s\t%s\n' "$1" "$2" "$3" > "$OUT/$2.result"; }  # PASS|FAIL 이름 설명

# svc <이름> <이미지> <준비 로그> <종료 로그> <종료 신호> <HTTP 주소 또는 -> [run 플래그...]
# 백그라운드로 실행 → 준비 로그 확인 → (HTTP 확인) → stop → 이미지가 지정한 신호로 스스로 정리하며 끝났는지 확인
svc() {
  local name=$1 image=$2 ready=$3 bye=$4 signal=$5 http=$6; shift 6
  local id log t0 up=0 pid code= t1 t2 got
  "$G" rm -f "it-$name" >/dev/null 2>&1
  t0=$(ms)
  if ! id=$("$G" run -d --name "it-$name" "$@" "$image" 2>"$OUT/$name.err"); then
    result FAIL "$name" "run 실패: $(tail -n 1 "$OUT/$name.err")"; return
  fi
  log=$ROOT/containers/$id/container.log
  while [ $(( $(ms) - t0 )) -lt $(( READY_TIMEOUT * 1000 )) ]; do
    grep -qE -- "$ready" "$log" 2>/dev/null && { up=1; break; }
    sleep 0.2
  done
  t1=$(( $(ms) - t0 ))
  if [ $up -eq 0 ]; then
    result FAIL "$name" "${READY_TIMEOUT}초 안에 준비되지 않음: $(tail -n 1 "$log" | cut -c1-200)"; "$G" rm -f "it-$name" >/dev/null; return
  fi
  if [ "$http" != - ]; then
    pid=$("$G" ps -a | awk -v i="$id" '$1==i{print $4}')
    code=$(nsenter -t "$pid" -n curl -s -m 5 --retry 5 --retry-connrefused --retry-delay 1 -o /dev/null -w '%{http_code}' "http://127.0.0.1$http")
  fi
  t2=$(ms); "$G" stop -t 20 "it-$name" >/dev/null; t2=$(( $(ms) - t2 ))
  got=$(jq -r '.stopSignal // "SIGTERM"' "$ROOT/state/$id.json")
  if [ "$http" != - ] && [ "$code" != 200 ]; then
    result FAIL "$name" "HTTP $code (기대 200)"
  elif [ "$got" != "$signal" ]; then
    result FAIL "$name" "종료 신호 $got (기대 $signal)"
  elif ! grep -qaE -- "$bye" "$log"; then
    result FAIL "$name" "정상 종료 로그가 없음: $(tail -n 1 "$log" | cut -c1-200)"
  else
    result PASS "$name" "준비 ${t1}ms${code:+, HTTP $code}, $signal 로 ${t2}ms 만에 정상 종료"
  fi
  "$G" rm "it-$name" >/dev/null
}

# one <이름> <기대 종료 코드> <출력에 있어야 할 패턴> <run 인자...> : 한 번 실행하고 끝나는 이미지
one() {
  local name=$1 want=$2 pattern=$3; shift 3
  local t0 rc; t0=$(ms)
  "$G" run --rm "$@" >"$OUT/$name.out" 2>&1 </dev/null; rc=$?
  if [ $rc -ne "$want" ]; then
    result FAIL "$name" "종료 코드 $rc (기대 $want): $(tail -n 1 "$OUT/$name.out" | cut -c1-200)"
  elif ! grep -qE -- "$pattern" "$OUT/$name.out"; then
    result FAIL "$name" "출력에 '$pattern' 없음: $(tail -n 1 "$OUT/$name.out" | cut -c1-200)"
  else
    result PASS "$name" "$(( $(ms) - t0 ))ms, $(grep -m1 -E -- "$pattern" "$OUT/$name.out" | cut -c1-100)"
  fi
}

NAMES=()
job() { # 동시에 JOBS개까지만 실행한다
  NAMES+=("$2")
  while [ "$(jobs -rp | wc -l)" -ge "$JOBS" ]; do wait -n; done
  "$@" &
}

job svc nginx      nginx            'start worker process'            'SIGQUIT\) received, shutting down'  SIGQUIT  /
job svc postgres   postgres         'init process complete'           'received fast shutdown request'     SIGINT   - -e POSTGRES_PASSWORD=secret
job svc redis      redis            'Ready to accept connections'     'Redis is now ready to exit'         SIGTERM  -
job svc httpd      httpd            'resuming normal operations'      'caught SIGWINCH, shutting down'     SIGWINCH /
job svc prometheus prom/prometheus  'Server is ready to receive web'  'See you next time'                  SIGTERM  /-/ready
job svc mysql      mysql            'port: 3306'                      'Shutdown complete'                  SIGTERM  - -e MYSQL_ROOT_PASSWORD=secret
job svc grafana    grafana/grafana  'HTTP Server Listen'              'Shutdown started'                   SIGTERM  -
job one python      0 '^3\.[0-9]+'                 python python -c 'import platform, ssl, sqlite3; print(platform.python_version())'
job one node        0 '^v[0-9]+'                   node node -e 'console.log(process.version)'
job one hello-world 0 'Hello from Docker'          hello-world
job one flux-cli    0 'flux version 2\.3\.0'       ghcr.io/fluxcd/flux-cli:v2.3.0 --version
job one busybox     0 '^BusyBox'                   quay.io/prometheus/busybox:latest busybox
job one pg-no-pass  1 'You must specify POSTGRES_PASSWORD' postgres
job one bad-command 1 'no such file or directory'  alpine /no/such/binary
wait

fail=0
for name in "${NAMES[@]}"; do
  IFS=$'\t' read -r verdict _ detail < "$OUT/$name.result" || { verdict=FAIL; detail="결과 없음"; }
  printf '%-5s %-12s %s\n' "$verdict" "$name" "$detail"
  [ "$verdict" = PASS ] || fail=$((fail + 1))
done
echo
echo "$(( ${#NAMES[@]} - fail ))/${#NAMES[@]} 통과"
[ $fail -eq 0 ]
