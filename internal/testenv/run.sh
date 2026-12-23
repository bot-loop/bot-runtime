#!/usr/bin/env bash
# Postgres와 Temporal 개발 서버를 띄워 통합 테스트를 실행하고, 끝나면 자기가 만든 컨테이너를 지운다
set -euo pipefail
cd "$(dirname "$0")/../.."

# bot-deploy의 versions.yaml과 같은 버전. Temporal CLI 1.11.0에 서버 1.33.0이 들어 있다
postgres_image=ghcr.io/cloudnative-pg/postgresql:18.7-202612210809-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54
temporal_image=temporalio/temporal:1.11.0@sha256:6a61f3ebaed5f315cec908d140fc2837d2f81ff8bacd006cbbcb9ad7285ed1fa
migrate=github.com/bot-loop/bot-deploy/tools/migrate@43f526c95851ebc7f3adbe53b419ab9078922230

tmp=$(mktemp -d)
postgres=bot-runtime-itest-postgres-$$
temporal=bot-runtime-itest-temporal-$$
cleanup() {
  docker rm -f -v "$postgres" "$temporal" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# wait_ready <컨테이너> <명령...>: 컨테이너 안에서 명령이 성공할 때까지 기다림
wait_ready() {
  local deadline=$((SECONDS + 60))
  until docker exec "$@" >"$tmp/ready" 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "60초 안에 시작하지 않음: $1" >&2
      cat "$tmp/ready" >&2
      docker logs "$1" >&2
      return 1
    fi
    sleep 0.5
  done
}

# 인코딩과 로캘은 bot-deploy의 initdb와 같다
docker run -d --name "$postgres" -p 127.0.0.1::5432 --tmpfs /tmp --entrypoint bash "$postgres_image" -euc '
  initdb -D /tmp/pg -U postgres --encoding=UTF8 --locale=C --auth-local=trust --auth-host=scram-sha-256 >/dev/null
  echo "host all all all scram-sha-256" >>/tmp/pg/pg_hba.conf
  exec postgres -D /tmp/pg -c listen_addresses="*" -c unix_socket_directories=/tmp' >/dev/null
docker run -d --name "$temporal" -p 127.0.0.1::7233 "$temporal_image" \
  server start-dev --ip 0.0.0.0 --headless >/dev/null
wait_ready "$postgres" pg_isready -q -h 127.0.0.1
wait_ready "$temporal" temporal operator cluster health

# 운영의 마이그레이션 역할처럼 superuser가 아니다. CREATEDB는 테스트마다 DB를 만드는 데 쓴다
password=$(openssl rand -hex 16)
docker exec "$postgres" psql -qX -v ON_ERROR_STOP=1 -h /tmp -U postgres \
  -c "CREATE ROLE runtime LOGIN CREATEDB PASSWORD '$password'"
postgres_address=$(docker port "$postgres" 5432/tcp)
temporal_address=$(docker port "$temporal" 7233/tcp)
GOBIN=$tmp go install "$migrate"

ITEST_POSTGRES_URL="postgres://runtime:$password@$postgres_address/postgres?sslmode=disable" \
  ITEST_TEMPORAL_ADDRESS=$temporal_address \
  ITEST_MIGRATE=$tmp/migrate \
  go test -race -count=1 -v -tags integration ./... | tee "$tmp/output"
if grep -E '^ *--- SKIP' "$tmp/output" >"$tmp/skipped"; then
  echo "건너뛴 테스트가 있음" >&2
  cat "$tmp/skipped" >&2
  exit 1
fi
