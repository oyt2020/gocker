# shellcheck shell=bash
# 테스트 스크립트를 호스트의 컨테이너와 분리한다. 다른 스크립트가 맨 앞에서 source로 불러온다 (작업 디렉터리를 바꾸기 전에).
#
# 스크립트를 별도 마운트 네임스페이스에서 다시 실행하고, 그 안에서만 두 폴더를 빈 폴더로 덮는다.
#   /var/lib/gocker  gocker의 레코드와 번들
#   /run/runc        runc의 컨테이너 목록
# 그래서 호스트에 있던 컨테이너는 스크립트에 보이지 않고, 목록에 있는 것을 모두 지워도 이번 실행이 만든 것만 지워진다.
# 이미지(/var/lib/gocker/images)는 다시 받지 않도록 호스트의 것을 그대로 쓴다.
#
# 스크립트가 끝나면(EXIT) isolate_cleanup이 만든 것을 치운다. 자기 EXIT trap을 거는 스크립트는 그 안에서 불러야 한다.
# 강제로(SIGKILL) 죽으면 /var/lib/gocker-test.* 와 컨테이너가 남는다.

[ "$(id -u)" -eq 0 ] || { echo "root 권한이 필요합니다" >&2; exit 1; }

# 호스트의 네임스페이스 번호를 넘겨, 새 네임스페이스에서 다시 실행된 것인지 구분한다
if [ -z "${GOCKER_TEST_HOST_MNT:-}" ] || [ "$GOCKER_TEST_HOST_MNT" = "$(readlink /proc/self/ns/mnt)" ]; then
  GOCKER_TEST_HOST_MNT=$(readlink /proc/self/ns/mnt) exec unshare -m bash "$0" "$@"
fi
unset GOCKER_TEST_HOST_MNT   # 이 스크립트가 실행하는 다른 테스트 스크립트는 따로 분리되어야 한다
# 위의 변수가 셸에 남아 있었다면 분리되지 않은 채 여기까지 온다
if [ "$(readlink /proc/self/ns/mnt)" = "$(readlink /proc/1/ns/mnt)" ]; then
  echo "호스트와 분리되지 않았습니다. GOCKER_TEST_HOST_MNT 환경 변수를 지우고 다시 실행하세요" >&2; exit 1
fi

isolate_mount() {
  mkdir -p /var/lib/gocker/images /run/runc &&
  ISOLATE_DIR=$(mktemp -d /var/lib/gocker-test.XXXXXX) &&
  mkdir -p "$ISOLATE_DIR/root/images" "$ISOLATE_DIR/images" &&
  # /var/lib/gocker를 덮으면 호스트의 이미지 폴더가 가려지므로, 잠시 다른 곳에 붙였다가 옮긴다.
  # 지울 폴더($ISOLATE_DIR) 아래에는 이미지 폴더를 남기지 않는다.
  mount --bind /var/lib/gocker/images "$ISOLATE_DIR/images" &&
  mount --bind "$ISOLATE_DIR/root" /var/lib/gocker &&
  mount --bind "$ISOLATE_DIR/images" /var/lib/gocker/images &&
  umount "$ISOLATE_DIR/images" &&
  mount -t tmpfs -o mode=700 tmpfs /run/runc
}
isolate_mount || { echo "테스트를 호스트와 분리하지 못해 중단합니다" >&2; exit 1; }

# isolate_kill : 중간에 끊기면 실행 중이던 테스트가 컨테이너를 더 만들 수 있으니 먼저 끝낸다. shim은 컨테이너를 지우면 스스로 끝난다
isolate_kill() {
  local pid
  trap "" INT TERM HUP   # 신호가 한 번 더 와도 정리를 마친다 (timeout은 SIGTERM을 두 번 보낸다)
  for pid in $(pgrep --ns $$ --nslist mnt | grep -vx $$); do
    [ "$(cat "/proc/$pid/comm" 2>/dev/null)" = gocker-shim ] || kill -KILL "$pid" 2>/dev/null
  done
}

# isolate_cleanup : 이번 실행이 만든 컨테이너와 저장 폴더를 지운다
isolate_cleanup() {
  local g="${GOCKER:-./gocker}"
  isolate_kill
  "$g" ps -a -q 2>/dev/null | xargs -r -n1 "$g" rm -f >/dev/null 2>&1
  runc list -q 2>/dev/null | xargs -r -n1 runc delete -f >/dev/null 2>&1
  # 덮었던 것을 먼저 걷어야 폴더를 지울 수 있다. 걷지 못하면 이미지 폴더가 보일 수 있으니 지우지 않는다
  umount -l /run/runc /var/lib/gocker/images /var/lib/gocker &&
  rm -rf "$ISOLATE_DIR/root" &&
  rmdir "$ISOLATE_DIR/images" "$ISOLATE_DIR"
}
trap isolate_cleanup EXIT
