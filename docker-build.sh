#!/usr/bin/env bash
#
# build.sh - Linux/macOS Build Script
#
# This script automates the process of building and running the Docker container
# with version information dynamically injected at build time.

# Hidden feature: Preserve usage statistics across rebuilds
# Usage: ./docker-build.sh --with-usage
# First run prompts for management API key, saved outside the source tree

set -euo pipefail

if (( $# == 0 )); then
  WITH_USAGE=false
elif [[ $# -eq 1 && "$1" == "--with-usage" ]]; then
  WITH_USAGE=true
else
  printf 'Usage: %s [--with-usage]\n' "$0" >&2
  exit 2
fi

STATE_HOME="${XDG_STATE_HOME:-}"
if [[ -z "${STATE_HOME}" ]]; then
  if [[ -n "${HOME:-}" ]]; then
    STATE_HOME="${HOME}/.local/state"
  else
    STATE_HOME="${TMPDIR:-/tmp}/cli-proxy-api-state"
  fi
fi
STATS_DIR="${CLI_PROXY_API_DOCKER_STATS_DIR:-${STATE_HOME}/cli-proxy-api/docker-build/stats}"
STATS_FILE="${STATS_DIR}/usage_backup.json"
SECRET_FILE="${STATS_DIR}/api_secret"
CONFIG_DIR=""
CONFIG_FILE=""

configure_local_config() {
  if [[ -n "${CLI_PROXY_CONFIG_DIR:-}" ]]; then
    CONFIG_DIR="${CLI_PROXY_CONFIG_DIR}"
  elif [[ -f "./config/config.yaml" ]]; then
    CONFIG_DIR="./config"
  elif [[ -f "./config.yaml" ]]; then
    CONFIG_DIR="."
    export CLI_PROXY_CONFIG_DIR="."
    echo "Using legacy ./config.yaml. Move it to ./config/config.yaml for the new default layout."
  else
    echo "Error: config file not found."
    echo "Create one with: mkdir -p config && cp config.example.yaml config/config.yaml"
    exit 1
  fi

  CONFIG_FILE="${CONFIG_DIR%/}/config.yaml"
  if [[ ! -f "${CONFIG_FILE}" ]]; then
    echo "Error: config file not found: ${CONFIG_FILE}"
    exit 1
  fi
}

get_port() {
  local port
  port=$(grep -E "^port:" "${CONFIG_FILE}" | sed -E 's/^port: *["'"'"']?([0-9]+)["'"'"']?.*$/\1/' || true)
  if [[ -n "${port}" ]]; then
    echo "${port}"
  else
    echo "8317"
  fi
}

export_stats_api_secret() {
  if [[ -f "${SECRET_FILE}" ]]; then
    API_SECRET=$(cat "${SECRET_FILE}")
  else
    if [[ ! -d "${STATS_DIR}" ]]; then
      mkdir -p "${STATS_DIR}"
    fi
    echo "First time using --with-usage. Management API key required."
    read -r -p "Enter management key: " -s API_SECRET
    echo
    echo "${API_SECRET}" > "${SECRET_FILE}"
    chmod 600 "${SECRET_FILE}"
  fi
}

service_is_ready() {
  local http_code
  http_code=$(curl -s --max-time 1 -o /dev/null -w "%{http_code}" "http://localhost:$1/") &&
    [[ "${http_code}" == "200" ]]
}

check_container_running() {
  local port
  port=$(get_port)

  if ! service_is_ready "${port}"; then
    echo "Error: cli-proxy-api service is not responding at localhost:${port}"
    echo "Please start the container first or use without --with-usage flag."
    exit 1
  fi
}

export_stats() {
  local port
  port=$(get_port)

  if [[ ! -d "${STATS_DIR}" ]]; then
    mkdir -p "${STATS_DIR}"
  fi
  check_container_running
  echo "Exporting usage statistics..."
  EXPORT_RESPONSE=$(curl -s -w "\n%{http_code}" -H "X-Management-Key: ${API_SECRET}" \
    "http://localhost:${port}/v0/management/usage/export")
  HTTP_CODE=$(echo "${EXPORT_RESPONSE}" | tail -n1)
  RESPONSE_BODY=$(echo "${EXPORT_RESPONSE}" | sed '$d')

  if [[ "${HTTP_CODE}" != "200" ]]; then
    echo "Export failed (HTTP ${HTTP_CODE}): ${RESPONSE_BODY}"
    exit 1
  fi

  if ! (umask 077; set -o noclobber; printf '%s\n' "${RESPONSE_BODY}" > "${STATS_FILE}"); then
    printf 'Could not save usage backup at %s; service restart cancelled.\n' "${STATS_FILE}" >&2
    return 1
  fi
  echo "Statistics exported to ${STATS_FILE}"
}

import_stats() {
  local port response status body
  port=$(get_port)

  echo "Importing usage statistics..."
  if ! response=$(curl -sS -w "\n%{http_code} %{content_type}" -X POST \
    -H "X-Management-Key: ${API_SECRET}" \
    -H "Content-Type: application/json" \
    --data-binary @"${STATS_FILE}" \
    "http://localhost:${port}/v0/management/usage/import"); then
    printf 'Import request failed. Usage backup retained at %s\n' "${STATS_FILE}" >&2
    return 1
  fi
  status=${response##*$'\n'}
  body=${response%$'\n'*}
  if [[ "${status%% *}" != "200" ]]; then
    printf 'Import failed (HTTP %s): %s\nUsage backup retained at %s\n' \
      "${status%% *}" "${body}" "${STATS_FILE}" >&2
    return 1
  fi
  if [[ "${status}" != '200 application/json' && "${status}" != '200 application/json;'* ]] ||
    [[ "${body}" != *[![:space:]]* ]]; then
    printf 'Import did not return a usage result. Usage backup retained at %s\n' "${STATS_FILE}" >&2
    return 1
  fi

  rm -f -- "${STATS_FILE}"
  echo "Statistics imported successfully"
}

wait_for_service() {
  local port
  port=$(get_port)

  echo "Waiting for service to be ready..."
  for _ in {1..30}; do
    if service_is_ready "${port}"; then
      sleep 2
      return 0
    fi
    sleep 1
  done
  printf 'Error: service is not ready at localhost:%s. Usage backup retained at %s\n' \
    "${port}" "${STATS_FILE}" >&2
  return 1
}

configure_local_config

if [[ "${WITH_USAGE}" == "true" ]]; then
  if [[ -e "${STATS_FILE}" || -L "${STATS_FILE}" ]]; then
    printf 'Usage backup already exists at %s. Restore it and move it out of this location before rebuilding.\n' \
      "${STATS_FILE}" >&2
    exit 1
  fi
  export_stats_api_secret
fi

# --- Step 1: Choose Environment ---
echo "Please select an option:"
echo "1) Run using Pre-built Image (Recommended)"
echo "2) Build from Source and Run (For Developers)"
read -r -p "Enter choice [1-2]: " choice

# --- Step 2: Execute based on choice ---
case "$choice" in
  1)
    echo "--- Running with Pre-built Image ---"
    if [[ "${WITH_USAGE}" == "true" ]]; then
      export_stats
    fi
    docker compose up -d --remove-orphans --no-build
    if [[ "${WITH_USAGE}" == "true" ]]; then
      wait_for_service
      import_stats
    fi
    echo "Services are starting from remote image."
    echo "Run 'docker compose logs -f' to see the logs."
    ;;
  2)
    echo "--- Building from Source and Running ---"

    # Get Version Information
    VERSION="$(git describe --tags --always --dirty)"
    COMMIT="$(git rev-parse HEAD)"
    BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

    echo "Building with the following info:"
    echo "  Version: ${VERSION}"
    echo "  Commit: ${COMMIT}"
    echo "  Build Date: ${BUILD_DATE}"
    echo "----------------------------------------"

    # Build and start the services with a local-only image tag
    export CLI_PROXY_IMAGE="cli-proxy-api:local"

    echo "Preparing management panel asset..."
    ./scripts/prepare-management-panel.sh

    echo "Building the Docker image..."
    docker compose build \
      --build-arg VERSION="${VERSION}" \
      --build-arg COMMIT="${COMMIT}" \
      --build-arg BUILD_DATE="${BUILD_DATE}"

    if [[ "${WITH_USAGE}" == "true" ]]; then
      export_stats
    fi

    echo "Starting the services..."
    docker compose up -d --remove-orphans --pull never

    if [[ "${WITH_USAGE}" == "true" ]]; then
      wait_for_service
      import_stats
    fi

    echo "Build complete. Services are starting."
    echo "Run 'docker compose logs -f' to see the logs."
    ;;
  *)
    echo "Invalid choice. Please enter 1 or 2."
    exit 1
    ;;
esac
