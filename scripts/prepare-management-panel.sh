#!/usr/bin/env bash

set -euo pipefail

PANEL_REPO="${PANEL_REPO:-Pyrokine/Cli-Proxy-API-Management-Center}"
PANEL_TAG="${PANEL_TAG:-v1.29.2-aug.1}"
PANEL_OUTPUT="${PANEL_OUTPUT:-static/management.html}"
PANEL_SOURCE="${PANEL_SOURCE:-}"

output_dir="$(dirname "${PANEL_OUTPUT}")"
mkdir -p "${output_dir}"

release_json="$(mktemp)"
temp_asset="$(mktemp "${output_dir}/.management.XXXXXX")"
cleanup() {
  rm -f "${release_json}" "${temp_asset}"
}
trap cleanup EXIT

source_description=""
if [[ -n "${PANEL_SOURCE}" ]]; then
  if [[ ! -f "${PANEL_SOURCE}" ]]; then
    echo "Error: management panel source not found: ${PANEL_SOURCE}" >&2
    exit 1
  fi
  cp "${PANEL_SOURCE}" "${temp_asset}"
  source_description="${PANEL_SOURCE}"
else
  auth_header=()
  if [[ -n "${GH_TOKEN:-}" ]]; then
    auth_header=(-H "Authorization: Bearer ${GH_TOKEN}")
  fi

  curl -fsSL \
    -H 'Accept: application/vnd.github+json' \
    -H 'User-Agent: cli-proxy-api-docker-build' \
    "${auth_header[@]}" \
    "https://api.github.com/repos/${PANEL_REPO}/releases/tags/${PANEL_TAG}" \
    > "${release_json}"

  python3 -I - "${release_json}" "${PANEL_TAG}" "${temp_asset}" "${PANEL_SERVER_TAG:-}" <<'PY'
import hashlib
import json
import re
import subprocess
import sys
from html.parser import HTMLParser
from pathlib import Path


def release_version(tag):
    match = re.fullmatch(r"v([0-9]+)\.([0-9]+)\.([0-9]+)(?:-aug\.([0-9]+))?", tag)
    if not match:
        raise SystemExit(f"unsupported stable release tag: {tag!r}")
    parts = tuple(int(part) if part is not None else -1 for part in match.groups())
    if any(part >= 2**64 for part in parts):
        raise SystemExit(f"unsupported stable release tag: {tag!r}")
    return parts


class PanelMetadata(HTMLParser):
    def __init__(self):
        super().__init__()
        self.in_head = True
        self.versions = {}

    def handle_starttag(self, tag, attrs):
        if tag == "body":
            self.in_head = False
        if self.in_head and tag == "meta":
            meta = dict(attrs)
            name = meta.get("name")
            if name in {"cpam-version", "cpam-minimum-server-version"}:
                if name in self.versions:
                    raise SystemExit(f"duplicate panel metadata: {name}")
                self.versions[name] = meta.get("content")

    def handle_endtag(self, tag):
        if tag == "head":
            self.in_head = False


release_file, expected_tag, temp_asset, server_tag = sys.argv[1:]
with open(release_file, encoding="utf-8") as fh:
    release = json.load(fh)

actual_tag = release.get("tag_name")
if actual_tag != expected_tag:
    raise SystemExit(f"management panel tag mismatch: expected {expected_tag}, got {actual_tag!r}")

assets = [asset for asset in release.get("assets", []) if asset.get("name") == "management.html"]
if server_tag and len(assets) != 1:
    raise SystemExit(f"expected one management.html release asset for {expected_tag}")
asset = next((asset for asset in assets if asset.get("browser_download_url")), None)
if asset is None:
    raise SystemExit(f"management.html release asset not found for {expected_tag}")

if server_tag:
    release_version(expected_tag)
    if release.get("draft") is not False or release.get("prerelease") is not False:
        raise SystemExit(f"management panel is not a published stable release: {expected_tag}")
    digest = asset.get("digest") or ""
    if not re.fullmatch(r"sha256:[0-9a-fA-F]{64}", digest):
        raise SystemExit(f"management.html has no valid SHA-256 digest for {expected_tag}")
    declarations = re.findall(
        r"^[ \t]*[-*]?[ \t]*Required server[ \t]*:[^\r\n]*", release.get("body") or "", re.I | re.M
    )
    prefix = "- Required server: CLIProxyAPI "
    if len(declarations) != 1 or not declarations[0].strip().startswith(prefix):
        raise SystemExit(f"expected one Required server declaration for {expected_tag}")
    minimum = declarations[0].strip()[len(prefix):]
    if release_version(server_tag) < release_version(minimum):
        raise SystemExit(f"management panel {expected_tag} requires CPA {minimum} or newer; building {server_tag}")

subprocess.run(["curl", "-fsSL", "-o", temp_asset, "--", asset["browser_download_url"]], check=True)
if server_tag:
    content = Path(temp_asset).read_bytes()
    if "sha256:" + hashlib.sha256(content).hexdigest() != digest.lower():
        raise SystemExit(f"management.html SHA-256 mismatch for {expected_tag}")
    panel = PanelMetadata()
    panel.feed(content.decode("utf-8"))
    panel.close()
    if panel.versions != {"cpam-version": expected_tag, "cpam-minimum-server-version": minimum[1:]}:
        raise SystemExit(f"management.html metadata does not match release {expected_tag} (requires CPA {minimum})")
PY
  source_description="${PANEL_REPO}@${PANEL_TAG}"
fi

test -s "${temp_asset}"
if grep -q 'Management panel asset is not included in this Docker image' "${temp_asset}"; then
  echo "Error: downloaded management panel is the fallback page" >&2
  exit 1
fi

mv -f "${temp_asset}" "${PANEL_OUTPUT}"
echo "Prepared ${PANEL_OUTPUT} from ${source_description}"
