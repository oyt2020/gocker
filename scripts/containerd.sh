# shellcheck shell=bash
# fulltest.sh가 쓰는 containerd 컨테이너를 만들고 치운다.
# containerd는 isolate.sh로 분리되지 않으므로, 이번 실행이 만든 것만 지워야 한다. 그래서 이름이 이미 있으면 실패하는 명령으로
# 만들고, 성공한 직후 $CTR_MADE 폴더에 기록하고, 기록이 있는 것만 지운다.
# 테스트 명령은 서브셸에서 실행되므로, 부모 셸의 정리 단계에서도 보이도록 변수가 아닌 파일에 기록한다.
# 만든 뒤 기록하기 전에 죽으면 만든 것이 남을 수 있지만, 원래 있던 것을 지우는 일은 없다.
#
# 필요한 변수: CTR(컨테이너 이름), CTR_NS(테스트 전용 네임스페이스), CTR_MADE(기록 폴더)

CTR_IMAGE=docker.io/library/alpine:latest

# ctr_new_ns : 테스트 전용 네임스페이스를 만든다
ctr_new_ns() { ctr namespaces create "$CTR_NS" && touch "$CTR_MADE/ns"; }

# ctr_run <네임스페이스> : 컨테이너를 만들고 백그라운드로 실행한다
ctr_run() {
  ctr -n "$1" images pull "$CTR_IMAGE" >/dev/null &&
  ctr -n "$1" container create "$CTR_IMAGE" "$CTR" sleep 3000 && touch "$CTR_MADE/ctr-$1" &&
  ctr -n "$1" task start -d "$CTR"
}

# clean_containerd : 이번 실행이 만든 것만 지운다. 지운 것은 기록에서 빼므로 여러 번 불러도 된다
clean_containerd() {
  local ns
  for ns in default "$CTR_NS"; do
    [ -e "$CTR_MADE/ctr-$ns" ] || continue
    ctr -n "$ns" task rm -f "$CTR" >/dev/null 2>&1
    ctr -n "$ns" container rm "$CTR" >/dev/null 2>&1 && rm "$CTR_MADE/ctr-$ns"
  done
  [ -e "$CTR_MADE/ns" ] || return 0
  ctr -n "$CTR_NS" images ls -q 2>/dev/null | xargs -r ctr -n "$CTR_NS" images rm --sync >/dev/null 2>&1
  ctr namespaces rm "$CTR_NS" >/dev/null 2>&1 && rm "$CTR_MADE/ns"
}
