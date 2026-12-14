#!/usr/bin/env bash
# Boots skill-dock in enterprise mode with a reproducible demo fixture:
# a local npm-shaped registry for the demo packages listed in
# fixtures/enterprise/demo/packages.tsv, static principals for tenant-a and
# tenant-b, and an ed25519 signing key. The fixture catalog releases are
# recorded through the real release-record import, so the pinned digests come
# from the tarballs themselves.
#
# Prints the client configuration (tenant, token, keys file, registry) and keeps
# running until interrupted.
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
work=${ENTERPRISE_DEMO_WORK:-$(mktemp -d "${TMPDIR:-/tmp}/dsh-enterprise-demo.XXXXXX")}
port=${PORT:-18080}
npm_port=${NPM_PORT:-18081}
key_id=${KEY_ID:-enterprise-demo-2026-12}
packages_file=${PACKAGES_FILE:-$repo_root/fixtures/enterprise/demo/packages.tsv}

mkdir -p "$work"/{registry/tarballs,keys,build}

openssl genpkey -algorithm ed25519 -out "$work/keys/signing-key.pem" 2>/dev/null
openssl pkey -in "$work/keys/signing-key.pem" -pubout -out "$work/keys/public.pem" 2>/dev/null

: > "$work/releases.tsv"
while IFS=$'\t' read -r package_name version; do
  [ -n "$package_name" ] || continue
  source_dir="$repo_root/fixtures/enterprise/demo/$package_name/$version"
  if [ ! -f "$source_dir/SKILL.md" ]; then
    echo "missing demo skill source: $source_dir" >&2
    exit 1
  fi
  safe_name=${package_name#@}
  safe_name=${safe_name//\//-}
  stage="$work/build/$safe_name@$version"
  mkdir -p "$stage/package"
  cp "$source_dir/SKILL.md" "$source_dir/package.json" "$stage/package/"
  tarball="$safe_name-$version.tgz"
  (cd "$stage" && tar -czf "$work/registry/tarballs/$tarball" package)
  integrity="sha512-$(openssl dgst -sha512 -binary "$work/registry/tarballs/$tarball" | openssl base64 -A)"
  shasum=$(openssl dgst -sha1 "$work/registry/tarballs/$tarball" | awk '{print $NF}')
  manifest_digest="sha256:$(openssl dgst -sha256 "$source_dir/SKILL.md" | awk '{print $NF}')"
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$package_name" "$version" "$tarball" "$integrity" "$shasum" "$manifest_digest" >> "$work/releases.tsv"
done < "$packages_file"

node "$repo_root/scripts/enterprise-demo/prepare-fixture.mjs" "$work" "$npm_port" "$key_id"

node "$repo_root/scripts/enterprise-demo/npm-fixture.mjs" "$work" "$npm_port" &
npm_pid=$!
server_pid=""
cleanup() {
  [ -n "$server_pid" ] && kill "$server_pid" 2>/dev/null || true
  kill "$npm_pid" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

go build -o "$work/skill-registry" "$repo_root/cmd/skill-registry"

GIN_MODE=release \
ENTERPRISE_MODE=1 ENTERPRISE_DEBUG=1 \
ENTERPRISE_AUTH_MODE=static \
ENTERPRISE_FIXTURE="$work/fixture.json" \
ENTERPRISE_SIGNING_KEY_PATH="$work/keys/signing-key.pem" \
ENTERPRISE_SIGNING_KEY_ID="$key_id" \
PORT="$port" \
SKILL_REGISTRY_DATABASE_URL="file:$work/skill-registry.db" \
SKILL_REGISTRY_SHARED_WORKSPACE_ROOT="$work/packaging-workspaces" \
SKILL_REGISTRY_ARTIFACT_READ_URL="http://127.0.0.1:$npm_port" \
SKILL_REGISTRY_PUBLIC_INSTALL_URL="http://127.0.0.1:$port/repository/skills-npm" \
SKILL_REGISTRY_AUTH_TOKENS_JSON='{}' \
"$work/skill-registry" &
server_pid=$!

for _ in $(seq 1 100); do
  if curl -fsS "http://127.0.0.1:$port/api/v1/enterprise/skills/policies/effective" \
    -H 'Authorization: Bearer demo-member-a' >/dev/null 2>&1; then
    break
  fi
  if ! kill -0 "$server_pid" 2>/dev/null; then
    echo "skill-dock exited during startup" >&2
    exit 1
  fi
  sleep 0.2
done

cat <<INFO

skill-dock enterprise demo is up.

  control plane     http://127.0.0.1:$port
  npm-shaped fixture http://127.0.0.1:$npm_port  (local files, no public registry)
  fixture           $work/fixture.json
  signing key id    $key_id
  keys for client   $work/keys/keys.json   (DSH_SKILL_CENTER_KEYS)
  database          $work/skill-registry.db

Tenants and tokens
  tenant-a admin   demo-admin-a    tenant-a member  demo-member-a
  tenant-b admin   demo-admin-b    tenant-b member  demo-member-b

Approved packages (visible to tenant-a only)
INFO
while IFS=$'\t' read -r pkg version _ _ _ digest; do
  printf '  %s@%s  %s\n' "$pkg" "$version" "$digest"
done < "$work/releases.tsv"
cat <<INFO

Try
  curl -s -H 'Authorization: Bearer demo-member-a' \\
    "http://127.0.0.1:$port/api/v1/enterprise/skills/@zenlix%2Fdsh-skill-demo/install-target?version=1.0.0"
  curl -s -X POST -H 'Authorization: Bearer demo-admin-a' \\
    "http://127.0.0.1:$port/api/v1/enterprise/debug/reset"

Client configuration (names the plugin reads)
  DSH_SKILL_CENTER_URL=http://127.0.0.1:$port
  DSH_TENANT_ID=tenant-a
  DSH_SKILL_CENTER_TOKEN=demo-member-a
  DSH_SKILL_CENTER_KEYS=$work/keys/keys.json
  # The install registry is the control plane itself: the skills CLI resolves
  # through its install-target gate, so there is no separate registry setting.
  # Port $npm_port serves the demo tarballs to the control plane only.

Press Ctrl-C to stop.
INFO

wait "$server_pid"
