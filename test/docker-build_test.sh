#!/usr/bin/env bash
set -euo pipefail

script="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/docker-build.sh"
root=$(mktemp -d /tmp/cpa-docker-build-test.XXXXXX)
trap 'rm -rf -- "$root"' EXIT
bin="$root/bin"
mkdir -p "$bin"
for tool in grep rm sed tail; do
  ln -s "$(command -v "$tool")" "$bin/$tool"
done

cat > "$bin/mock" <<'EOF'
#!/bin/bash
set -euo pipefail
backup="${CLI_PROXY_API_DOCKER_STATS_DIR}/usage_backup.json"
case "${0##*/}" in
  cat)
    printf 'key\n' >> calls
    [[ "$1" == "${CLI_PROXY_API_DOCKER_STATS_DIR}/api_secret" ]]
    printf '%s\n' "$(<"$1")"
    ;;
  curl)
    case "${!#}" in
      http://localhost:18317/)
        printf 'probe\n' >> calls
        if [[ -f restarted && "$SCENARIO" == not-ready ]]; then
          printf '503'
        else
          printf '200'
        fi
        ;;
      http://localhost:18317/v0/management/usage/export)
        printf 'export\n' >> calls
        [[ ! -f restarted && "$*" == *'X-Management-Key: synthetic-key'* ]]
        if [[ "$SCENARIO" == save-conflict ]]; then printf 'previous backup\n' > "$backup"; fi
        printf '%s\n200' "$PAYLOAD"
        ;;
      http://localhost:18317/v0/management/usage/import)
        printf 'import\n' >> calls
        [[ -f restarted && "$*" == *"@$backup"* && "$(<"$backup")" == "$PAYLOAD" ]]
        case "$SCENARIO" in
          http-error) printf '%s\n500 application/json' '{"error":"synthetic failure"}' ;;
          network-error) printf '%s\n200 application/json' '{"added":1'; exit 56 ;;
          empty-reply) printf '\n200 application/json' ;;
          wrong-reply) printf 'not a usage result\n200 text/plain' ;;
          *)
            printf '%s\n200 application/json; charset=utf-8' \
              '{"added":0,"skipped":1,"format":"usageBackupV4","warning":"maintenance incomplete"}'
            ;;
        esac
        ;;
      *) exit 99 ;;
    esac
    ;;
  docker)
    [[ "$1" == compose ]]
    printf 'docker-%s\n' "$2" >> calls
    case "$2" in
      build) ;;
      up) : > restarted ;;
      *) exit 99 ;;
    esac
    ;;
  git) printf 'synthetic-revision\n' ;;
  date) printf '2026-04-27T10:00:00Z\n' ;;
  sleep|prepare-management-panel.sh) ;;
  *) exit 99 ;;
esac
EOF
chmod +x "$bin/mock"
for tool in cat curl docker git date sleep; do
  ln -s mock "$bin/$tool"
done

payload='{"version":4,"synthetic":"usage backup bytes"}'
setup() {
  scenario=$1
  choice=${2:-1}
  fixture="$root/$scenario-$choice"
  mkdir -p "$fixture/stats" "$fixture/scripts"
  ln -s "$bin/mock" "$fixture/scripts/prepare-management-panel.sh"
  printf 'port: 18317\n' > "$fixture/config.yaml"
  printf 'synthetic-key\n' > "$fixture/stats/api_secret"
  printf 'other recovery data\n' > "$fixture/stats/retained.json"
  printf '%s\n' "$payload" > "$fixture/expected.json"
  : > "$fixture/calls"
  backup="$fixture/stats/usage_backup.json"
}

fail() {
  printf '%s (choice %s): %s\n%s\n' "$scenario" "$choice" "$1" "$output" >&2
  exit 1
}

run_script() {
  local expected_status=$1 status=0
  shift
  output=$(
    cd -- "$fixture" || exit 99
    env -i PATH="$bin" HOME="$fixture" CLI_PROXY_CONFIG_DIR="$fixture" \
      CLI_PROXY_API_DOCKER_STATS_DIR="$fixture/stats" SCENARIO="$scenario" PAYLOAD="$payload" \
      /bin/bash "$script" "$@" <<< "$choice" 2>&1
  ) || status=$?
  [[ $status -eq $expected_status ]] || fail "exit status $status, expected $expected_status"
}

setup invalid
rm -- "$fixture/config.yaml"
run_script 2 --unknown
[[ "$output" == Usage:* && ! -s "$fixture/calls" ]] || fail 'invalid flag reached configuration or authentication'
printf 'port: 18317\n' > "$fixture/config.yaml"
run_script 2 --with-usage unexpected
[[ "$output" == Usage:* && ! -s "$fixture/calls" ]] || fail 'extra argument reached configuration or authentication'

setup default
run_script 0
[[ "$(<"$fixture/calls")" == docker-up ]] || fail 'default build used usage preservation'

for choice in 1 2; do
  for scenario in not-ready http-error network-error empty-reply wrong-reply success; do
    setup "$scenario" "$choice"
    if [[ "$scenario" == success ]]; then
      run_script 0 --with-usage
      [[ "$output" == *'Statistics imported successfully'* ]] || fail 'import did not report success'
      [[ ! -e "$backup" ]] || fail 'successful import did not remove the backup'
      [[ -f "$fixture/stats/api_secret" ]] || fail 'successful import removed the API secret fixture'
      [[ -f "$fixture/stats/retained.json" ]] || fail 'successful import removed retained state'
      continue
    fi

    run_script 1 --with-usage
    cmp -s "$fixture/expected.json" "$backup" || fail 'backup contents changed after failure'
    [[ "$output" == *"Usage backup retained at $backup"* ]] || fail 'failure did not report the retained backup'
    [[ "$output" != *'Services are starting'* ]] || fail 'failed import reported starting services'
    [[ "$output" != *'Statistics imported successfully'* ]] || fail 'failed import reported success'
    case "$scenario" in
      not-ready)
        [[ "$output" == *'service is not ready'* ]] || fail 'readiness failure missing'
        [[ $(grep -c '^probe$' "$fixture/calls") -eq 31 ]] || fail 'readiness polling did not stop at its limit'
        if grep -q '^import$' "$fixture/calls"; then fail 'import started while service was unavailable'; fi
        ;;
      http-error) [[ "$output" == *'Import failed (HTTP 500)'* ]] || fail 'HTTP failure missing' ;;
      network-error) [[ "$output" == *'Import request failed'* ]] || fail 'network failure missing' ;;
      empty-reply|wrong-reply)
        [[ "$output" == *'Import did not return a usage result'* ]] || fail 'unconfirmed result was accepted'
        ;;
    esac
  done
done

setup save-conflict
run_script 1 --with-usage
[[ "$output" == *'Could not save usage backup'* ]] || fail 'backup write error was not reported'
[[ ! -e "$fixture/restarted" ]] || fail 'backup write failure did not stop the restart'
[[ "$(<"$backup")" == 'previous backup' ]] || fail 'backup created during export was overwritten'

setup pending
cp "$fixture/expected.json" "$backup"
run_script 1 --with-usage
[[ "$output" == *'Usage backup already exists'* ]] || fail 'retry did not report the pending backup'
[[ ! -s "$fixture/calls" ]] || fail 'retry attempted to overwrite a pending backup'
cmp -s "$fixture/expected.json" "$backup" || fail 'retry changed the pending backup'

printf 'Docker build usage recovery: offline tests passed\n'
