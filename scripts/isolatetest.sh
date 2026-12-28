#!/usr/bin/env bash
# 테스트 스크립트가 호스트에 있던 컨테이너를 건드리지 않고, 중간에 끊겨도 자기가 만든 것을 치우는지 확인한다.
# 사용법: go build -o gocker . && sudo bash scripts/isolatetest.sh
# 필요한 것: root, runc, jq, script(1), 네트워크, assets/alpine-minirootfs.tar.gz. 약 15초 걸린다.
# 이 스크립트도 분리되어 있어서, 여기서 말하는 "호스트"는 진짜 호스트가 아니라 이 스크립트의 네임스페이스다.
set -u
. "$(dirname "$0")/isolate.sh"
cd "$(dirname "$0")/.." || exit 1

G=./gocker
ARCHIVE=assets/alpine-minirootfs.tar.gz
TMP=$(mktemp -d)
# 이 스크립트가 중단되면 안쪽 스크립트들도 멈추고 스스로 치울 때까지 기다린다
stop_inner() {
  trap "" INT TERM HUP
  pkill -TERM --ns $$ --nslist mnt -x timeout
  while pgrep --ns $$ --nslist mnt -x timeout >/dev/null; do sleep 0.1; done
}
trap 'stop_inner; isolate_cleanup; rm -rf "$TMP"' EXIT
fail=0
check() { if [ "$2" = "$3" ]; then echo "PASS  $1"; else echo "FAIL  $1 (got '$2', want '$3')"; fail=1; fi; }

# 호스트에 원래 있던 컨테이너: imagetest.sh가 쓰는 이름의 gocker 컨테이너와, gocker가 모르는 runc 컨테이너
$G run -d --name it-nginx --rootfs $ARCHIVE sleep 300 >/dev/null || exit 1
mkdir -p "$TMP/bundle/rootfs" && tar -xzf $ARCHIVE -C "$TMP/bundle/rootfs" && runc spec -b "$TMP/bundle" || exit 1
jq '.process.terminal = false | .process.args = ["sleep", "300"]' "$TMP/bundle/config.json" > "$TMP/config.json" && mv "$TMP/config.json" "$TMP/bundle/config.json"
runc run -d -b "$TMP/bundle" other-runc >/dev/null 2>&1 </dev/null || exit 1

state() { $G ps -a | awk 'NR>1{print $1, $2, $3, $4}'; runc list | awk 'NR>1{print $1, $2, $3}' | sort; }
dirs()  { ls -d /var/lib/gocker-test.*; }
shims() { pgrep -x gocker-shim; }
BEFORE=$(state); DIRS=$(dirs); SHIMS=$(shims)
check "준비: 컨테이너 두 개가 실행 중" "$(echo "$BEFORE" | grep -ciE 'running')" 3   # gocker 목록에 하나, runc 목록에 둘

# 세 스크립트를 동시에 시작하고, 첫 정리와 컨테이너 생성이 지난 뒤에 중단시킨다
for s in e2e fulltest imagetest; do
  { OUT="$TMP/$s" timeout -k 30 10 bash scripts/$s.sh >"$TMP/$s.log" 2>&1 </dev/null; echo $? >"$TMP/$s.rc"; } &
done
wait
# 124는 시간이 되어 중단된 것이다. 이미지를 받지 못하면 그 전에 끝까지 실행되고 끝날 수도 있다
for s in e2e fulltest imagetest; do
  check "$s.sh가 실행됨" "$([ "$(cat "$TMP/$s.rc")" = 124 ] || grep -q "통과" "$TMP/$s.log" && echo yes)" yes
done
check "원래 있던 컨테이너가 그대로 실행 중" "$(state)" "$BEFORE"
check "중단된 스크립트가 만든 저장 폴더가 남지 않음" "$(dirs)" "$DIRS"
check "중단된 스크립트의 shim이 남지 않음" "$(shims)" "$SHIMS"
[ $fail -eq 0 ]
