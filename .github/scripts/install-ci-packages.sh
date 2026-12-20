#!/usr/bin/env bash
# Use isolated sources for disposable Ubuntu runners. Leave host APT settings intact.
set -euo pipefail
: "${RUNNER_TEMP:?Run inside GitHub Actions}"
source /etc/os-release
list=$(mktemp --suffix=.list "$RUNNER_TEMP/s2l-apt-XXXXXX")
trap 'rm -f "$list"' EXIT
chmod 644 "$list"

for mirror in https://archive.ubuntu.com/ubuntu https://mirrors.mit.edu/ubuntu; do
  echo "Installing test dependencies from $mirror"
  for suite in "$VERSION_CODENAME" "$VERSION_CODENAME-updates" "$VERSION_CODENAME-security"; do
    echo "deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] $mirror $suite main restricted universe multiverse"
  done > "$list"
  options=(-o "Dir::Etc::sourcelist=$list" -o Dir::Etc::sourceparts=-
           -o Acquire::Retries=1 -o Acquire::https::Timeout=15
           -o Acquire::Languages=none -o APT::Get::List-Cleanup=false)
  if sudo timeout 120 apt-get "${options[@]}" update --error-on=any &&
     sudo timeout 240 apt-get "${options[@]}" install -y --download-only "$@"; then
    sudo apt-get "${options[@]}" install -y --no-download "$@"
    exit 0
  fi
done
echo 'Failed to install test dependencies' >&2
exit 1
