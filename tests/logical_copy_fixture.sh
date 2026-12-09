#!/usr/bin/env bash
# Synthetic test-only controls, never included in an operational hook image.
set -euo pipefail
export PGSERVICEFILE=/credentials/pg_service.conf
sql() { psql -XqAt -v ON_ERROR_STOP=1 "service=$1" -c "$2"; }
case $1 in
 begin-copy)
  psql -XqAt -v ON_ERROR_STOP=1 service=target -c 'BEGIN; LOCK items IN SHARE MODE; SELECT pg_sleep(8); COMMIT;' >/copy-lock.log 2>&1 &
  for i in {1..100}; do [[ $(sql target "SELECT count(*) FROM pg_locks WHERE relation='items'::regclass AND mode='ShareLock' AND granted") == 1 ]] && break; sleep .05; done
  touch /copy-lock-ready
  for i in {1..100}; do
   if [[ $(sql target "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate<>'r'") != 0 ]]; then
    [[ $(sql target "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate<>'r'") != 0 ]]
    sql source "SET ROLE fixture_writer; INSERT INTO items(payload) SELECT 'during-copy' FROM generate_series(1,200); UPDATE items SET payload='updated-during-copy' WHERE id=1; DELETE FROM items WHERE id=2;"
    touch /concurrent-write-proven
    exit 0
   fi
   sleep .05
  done
  exit 1;;
 block-barrier)
  psql -XqAt -v ON_ERROR_STOP=1 service=target -c 'BEGIN; LOCK kubegres_upgrade_barrier IN SHARE MODE; SELECT pg_sleep(90); COMMIT;' >/barrier-lock.log 2>&1 &
  for i in {1..100}; do
   if [[ $(sql target "SELECT count(*) FROM pg_locks WHERE relation='kubegres_upgrade_barrier'::regclass AND mode='ShareLock' AND granted") == 1 ]]; then touch /barrier-lock-ready; wait; exit 0; fi
   sleep .05
  done
  exit 1;;
 lag)
  sql source 'ALTER TABLE items ADD COLUMN drift_probe text'
  if bash /logical-copy.sh check >/ddl-negative.log 2>&1; then echo 'DDL drift accepted' >&2; exit 1; fi
  sql source 'ALTER TABLE items DROP COLUMN drift_probe'
  cp /credentials/online.env /budget.env
  printf '\nMAX_LAG_BYTES=0\n' >> /budget.env
  if ONLINE_CONFIG=/budget.env bash /logical-copy.sh check >/budget-negative.log 2>&1; then echo 'WAL budget exhaustion accepted' >&2; exit 1; fi
  sql target 'ALTER SUBSCRIPTION kubegres_upgrade_sub DISABLE'
  # The real hook must reject an absent barrier / stopped receiver, not just
  # eventually time out on an unrelated query.
  if bash /logical-copy.sh check >/lag-negative.log 2>&1; then exit 1; fi
  sql target 'ALTER SUBSCRIPTION kubegres_upgrade_sub ENABLE'
  ;;
 check)
  read -r KUBEGRES_RUN_ID KUBEGRES_PLAN_DIGEST < /run-binding
  export KUBEGRES_RUN_ID KUBEGRES_PLAN_DIGEST
  exec bash /logical-copy.sh check;;
 *) exit 2;;
esac
