#!/usr/bin/env bash
# Postgres, Temporal 개발 서버, SeaweedFS를 띄워 통합 테스트를 실행하고, 끝나면 자기가 만든 컨테이너를 지운다
# 인자가 있으면 저장소 전체 대신 그 명령을 부른 폴더에서 실행한다
set -euo pipefail
caller=$PWD
cd "$(dirname "$0")/../.."

# bot-deploy의 versions.yaml과 같은 버전. Temporal CLI 1.11.0에 서버 1.33.0이 들어 있다
postgres_image=ghcr.io/cloudnative-pg/postgresql:18.7-202612210809-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54
temporal_image=temporalio/temporal:1.11.0@sha256:6a61f3ebaed5f315cec908d140fc2837d2f81ff8bacd006cbbcb9ad7285ed1fa
seaweedfs_image=chrislusf/seaweedfs:4.23@sha256:c6d6fb84b081f1f09bb089184ff4b45d2f163a1bfa8b354d04cf400c6e06f242
migrate=github.com/bot-loop/bot-deploy/tools/migrate@43f526c95851ebc7f3adbe53b419ab9078922230

tmp=$(mktemp -d)
postgres=bot-runtime-itest-postgres-$$
temporal=bot-runtime-itest-temporal-$$
seaweedfs=bot-runtime-itest-seaweedfs-$$
cleanup() {
  docker rm -f -v "$postgres" "$temporal" "$seaweedfs" >/dev/null 2>&1 || true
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
s3_secret_key=$(openssl rand -hex 16)
# 테스트마다 버킷을 만들고 버킷마다 볼륨을 7개씩 쓰므로 볼륨 수의 상한을 크게 둔다
docker run -d --name "$seaweedfs" -p 127.0.0.1::8333 -e S3_SECRET_KEY="$s3_secret_key" --entrypoint sh "$seaweedfs_image" -euc '
  echo "{\"identities\": [{\"name\": \"itest\", \"actions\": [\"Admin\", \"Read\", \"Write\", \"List\"],
    \"credentials\": [{\"accessKey\": \"itest\", \"secretKey\": \"$S3_SECRET_KEY\"}]}]}" >/etc/s3.json
  exec /entrypoint.sh server -ip=127.0.0.1 -ip.bind=0.0.0.0 -master.volumeSizeLimitMB=64 -volume.max=10000 \
    -filer -s3 -s3.port=8333 -s3.config=/etc/s3.json' >/dev/null
wait_ready "$postgres" pg_isready -q -h 127.0.0.1
wait_ready "$temporal" temporal operator cluster health
wait_ready "$seaweedfs" wget -q -O /dev/null http://127.0.0.1:8333/healthz

# 운영의 마이그레이션 역할처럼 superuser가 아니다. CREATEDB는 테스트마다 DB를 만드는 데 쓴다
password=$(openssl rand -hex 16)
docker exec "$postgres" psql -qX -v ON_ERROR_STOP=1 -h /tmp -U postgres \
  -c "CREATE ROLE runtime LOGIN CREATEDB PASSWORD '$password'"
postgres_address=$(docker port "$postgres" 5432/tcp)
temporal_address=$(docker port "$temporal" 7233/tcp)
s3_address=$(docker port "$seaweedfs" 8333/tcp)
GOBIN=$tmp go install "$migrate"

export ITEST_POSTGRES_URL="postgres://runtime:$password@$postgres_address/postgres?sslmode=disable" \
  ITEST_TEMPORAL_ADDRESS=$temporal_address \
  ITEST_S3_ENDPOINT=http://$s3_address ITEST_S3_ACCESS_KEY=itest ITEST_S3_SECRET_KEY=$s3_secret_key \
  ITEST_MIGRATE=$tmp/migrate
if [ $# -gt 0 ]; then
  cd "$caller"
  "$@"
  exit
fi
go test -race -count=1 -v -tags integration ./... | tee "$tmp/output"
if grep -E '^ *--- SKIP' "$tmp/output" >"$tmp/skipped"; then
  echo "건너뛴 테스트가 있음" >&2
  cat "$tmp/skipped" >&2
  exit 1
fi
