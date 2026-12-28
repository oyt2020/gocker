#!/usr/bin/env bash
# 테스트 스크립트의 정리 단계가, 준비에 실패하거나 이름이 겹쳐도 원래 있던 것을 지우지 않는지 모의 명령으로 확인한다.
# 사용법: sudo bash scripts/cleanuptest.sh
# 필요한 것: root. gocker, runc, ctr, systemctl은 모두 가짜로 바꿔 부르므로 실제 컨테이너와 이미지에는 영향이 없다. 약 15초 걸린다. 다른 테스트 스크립트와 동시에 실행하지 않는다.
set -u
. "$(dirname "$0")/isolate.sh" || exit 1
cd "$(dirname "$0")/.." || exit 1

T=$(mktemp -d) || exit 1
trap 'isolate_stop_inner; isolate_cleanup; rm -rf "$T"' EXIT
fail=0
check() { if [ "$2" = "$3" ]; then echo "PASS  $1"; else echo "FAIL  $1 (got '$2', want '$3')"; fail=1; fi; }

export LOG=$T/log DB=$T/db REAL_PATH=$PATH   # 불린 명령의 기록, 가짜 containerd의 저장소
mkdir -p "$T/bin"
# 가짜 gocker, runc, systemctl: 목록을 물으면 원래 있던 컨테이너가 하나 있다고 답한다
for c in gocker runc systemctl; do
  printf '#!/bin/sh\necho "%s $*" >>"$LOG"\ncase "$*" in "ps -a -q"|"list -q") echo existing;; esac\n' $c >"$T/bin/$c"
done
# 가짜 mount: MOUNT_FAIL번째로 불리면 실패한다
cat >"$T/bin/mount" <<'MOCK'
#!/bin/sh
echo x >>"$LOG.mount"
[ "$(wc -l <"$LOG.mount")" -eq "${MOUNT_FAIL:-0}" ] && exit 1
PATH=$REAL_PATH exec mount "$@"
MOCK
# 가짜 ctr: 네임스페이스는 폴더, 컨테이너와 이미지는 그 안의 파일. 이미 있는 이름으로 만들면 진짜처럼 실패한다
cat >"$T/bin/ctr" <<'MOCK'
#!/bin/bash
echo "ctr $*" >>"$LOG"
ns=default; [ "$1" = -n ] && { ns=$2; shift 2; }
case "$1 $2" in
  "namespaces create") mkdir "$DB/$3" ;;
  "namespaces rm")     rmdir "$DB/$3" ;;
  "images pull")       [ -z "${HANG:-}" ] || sleep 60; touch "$DB/$ns/image" ;;
  "images ls")         ls "$DB/$ns" | grep '^image' ;;
  "images rm")         rm "$DB/$ns/image" ;;
  "container create")  set -C; : >"$DB/$ns/$4" ;;
  "container rm")      rm "$DB/$ns/$3" ;;
  "task start")        [ -z "${START_FAIL:-}" ] ;;
esac 2>/dev/null
MOCK
chmod +x "$T"/bin/*
for c in gocker runc systemctl mount ctr; do   # /tmp가 noexec이면 진짜 명령이 불리므로 확인한다
  [ "$(PATH=$T/bin:$PATH command -v $c)" = "$T/bin/$c" ] || { echo "가짜 $c 명령을 쓸 수 없어 중단합니다" >&2; exit 1; }
done

deletes() { grep -cE '(^gocker| task| container| images| namespaces) rm |^runc delete' "$LOG"; }

############ 1. 분리하지 못하면 아무것도 하지 않고 끝난다
# tree <폴더> : 가짜 gocker로 테스트 스크립트를 실행할 저장소 사본
tree() { mkdir -p "$1" && cp -r scripts "$1/" && cp "$T/bin/gocker" "$1/"; }
# try <폴더> <스크립트> : 5초까지만 실행하고 종료 코드를 출력한다
try() { : >"$LOG"; rm -f "$LOG.mount"; (cd "$1" && PATH=$T/bin:$PATH OUT="$T/out" timeout --foreground -k 5 5 bash "scripts/$2" >"$T/try.log" 2>&1 </dev/null; echo $?); }

tree "$T/noiso"; rm "$T/noiso/scripts/isolate.sh"
tree "$T/full"
USERS=$(cd scripts && grep -l '^\. .*/isolate\.sh' ./*.sh | sort)
check "분리해서 실행하는 스크립트" "$(echo $USERS)" "./cleanuptest.sh ./e2e.sh ./fulltest.sh ./imagetest.sh ./isolatetest.sh"
for s in $USERS; do
  check "${s#./}: isolate.sh가 없으면 곧바로 끝남" "$(try "$T/noiso" "$s") $(wc -l <"$LOG")" "1 0"
done
DIRS=$(ls -d /var/lib/gocker-test.*)
for n in 1 2 3 4; do
  check "마운트가 ${n}번째에서 실패하면 곧바로 끝남" "$(MOUNT_FAIL=$n try "$T/full" fulltest.sh) $(wc -l <"$LOG")" "1 0"
done
check "분리에 실패해도 빈 폴더가 남지 않음" "$(ls -d /var/lib/gocker-test.*)" "$DIRS"

# 분리하지 않은 것과 같은 상태(ISOLATE_DIR이 지금 보이는 저장소가 아님)에서 정리 함수를 부른다
: >"$LOG"
(export PATH=$T/bin:$PATH GOCKER=gocker ISOLATE_DIR=$T; isolate_rm_all) 2>/dev/null
check "분리되지 않은 저장소에서는 정리 함수가 거부함" "$? $(wc -l <"$LOG")" "1 0"
: >"$LOG"
(export PATH=$T/bin:$PATH GOCKER=gocker; isolate_rm_all)
check "분리된 저장소에서는 정리 함수가 동작함" "$? $(deletes)" "0 2"

############ 2. containerd에서는 이번 실행이 만든 것만 지운다
try "$T/full" fulltest.sh >"$T/rc"
check "containerd 테스트 전에 중단하면 containerd에서 지우는 명령이 없음" "$(cat "$T/rc") $(grep -c '^gocker' "$LOG" | sed 's/^[1-9].*/실행됨/') $(grep -c '^ctr' "$LOG")" "124 실행됨 0"

CTR=c1; CTR_NS=ns1; CTR_MADE=$T/made; export CTR CTR_NS CTR_MADE
. scripts/containerd.sh || exit 1
# reset : 다른 사람의 컨테이너와 이미지가 있는 containerd
reset() { rm -rf "$DB" "$CTR_MADE"; mkdir -p "$DB/default" "$DB/other" "$CTR_MADE"; touch "$DB/default/theirs" "$DB/default/image" "$DB/other/c1" "$DB/other/image"; : >"$LOG"; }
# make <명령> : fulltest.sh의 테스트처럼 서브셸에서 실행한다
make()  { PATH=$T/bin:$PATH timeout -k 1 "${LIMIT:-20}" bash -c ". scripts/containerd.sh; $1" >/dev/null 2>&1 </dev/null; }
clean() { PATH=$T/bin:$PATH clean_containerd; }
db()    { (cd "$DB" && find . -mindepth 1 | sort | tr '\n' ' '); }

reset; BEFORE=$(db)
make 'ctr_run default && ctr_new_ns && ctr_run "$CTR_NS"'
check "(준비) 컨테이너 두 개와 네임스페이스를 만듦" "$? $(db)" "0 ./default ./default/c1 ./default/image ./default/theirs ./ns1 ./ns1/c1 ./ns1/image ./other ./other/c1 ./other/image "
clean
check "정상 실행: 만든 것만 지우고 나머지는 그대로" "$(db)" "$BEFORE"
: >"$LOG"; clean; clean
check "정리를 다시 불러도 지우는 명령이 없음" "$(wc -l <"$LOG")" 0

reset; touch "$DB/default/c1"; BEFORE=$(db)
make 'ctr_run default'; rc=$?; clean
check "컨테이너 이름이 겹치면 원래 있던 컨테이너를 보존" "$rc $(deletes) $(db)" "1 0 $BEFORE"

reset; mkdir "$DB/ns1"; touch "$DB/ns1/c1" "$DB/ns1/image"; BEFORE=$(db)
make 'ctr_new_ns && ctr_run "$CTR_NS"'; rc=$?; clean
check "네임스페이스 이름이 겹치면 그 안의 컨테이너와 이미지를 보존" "$rc $(deletes) $(db)" "1 0 $BEFORE"

reset; BEFORE=$(db)
START_FAIL=1 make 'ctr_run default'; rc=$?; clean
check "만들었지만 시작하지 못한 컨테이너는 지움" "$rc $(db)" "1 $BEFORE"

reset; touch "$DB/default/c1"; BEFORE=$(db)
HANG=1 LIMIT=1 make 'ctr_new_ns && ctr_run "$CTR_NS"'; rc=$?; clean
check "만드는 도중 끊기면 만든 네임스페이스만 지움" "$rc $(db)" "124 $BEFORE"
[ $fail -eq 0 ]
