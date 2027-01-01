#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Offline test for release-to-hub.sh: bash tools/release-to-hub_test.sh. Needs Go (the script builds the kinherd CLI).
# First the check of the hub's URL, then --upload-github against a folder that stands in for the GitHub release.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
fail=0

refused() { # URL: the script must stop and name a way that works
  local out
  out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --hub "$1" --key /nonexistent node-v0.0.1 2>&1)
  if [[ $out != *"ssh -L 8080:localhost:8080"*"--hub http://localhost:8080"* && $out != *"must start with https://"* ]]; then
    echo "FAIL: $1 not refused: $out"; fail=1
  fi
}
accepted() { # URL: the script must get past the URL check (it then stops at the missing --key)
  local out
  out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --hub "$1" --key /nonexistent node-v0.0.1 2>&1)
  if [[ $out != *"no publisher key"* ]]; then
    echo "FAIL: $1 refused: $out"; fail=1
  fi
}

refused http://192.0.2.10:8080
refused http://hub.example
refused http://user@hub.example:8080/x
refused http://localhost.example:8080
refused 'http://hub.example?@localhost'
refused 'http://hub.example#@localhost'
refused http://127.0.0.1.example
refused ftp://hub.example
accepted https://192.0.2.10:8443
accepted https://hub.example
accepted http://localhost:8080
accepted http://LocalHost:8080
accepted http://127.0.0.1:8080/
accepted "http://[::1]:8080"
# --no-push sends nothing, so any URL is fine
out=$(AIGW_HUB="" PATH=/usr/bin:/bin bash "$here/release-to-hub.sh" --no-push --key /nonexistent node-v0.0.1 2>&1)
[[ $out == *"no publisher key"* ]] || { echo "FAIL: --no-push: $out"; fail=1; }

# --upload-github
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
mkdir "$W/bin"
cat >"$W/bin/gh" <<'GH'
#!/usr/bin/env bash
# gh release upload TAG -R REPO --clobber FILE | gh release download TAG -R REPO -D DIR; $BREAK names a file that fails
set -eu
last=${!#}
echo "$2 ${last##*/}" >>"$W/calls"
case $2 in
  upload) [ "${last##*/}" != "${BREAK:-}" ]; cp "$last" "$W/github/" ;;
  download) mkdir -p "$last"; cp "$W"/github/* "$last/" ;;
  *) exit 1 ;;
esac
GH
chmod +x "$W/bin/gh"
export W
(cd "$here/../server" && go run ./cmd/kinherd keygen -out "$W" -name test) >/dev/null || exit 1

# The release as CI made it is on GitHub; the APK was added on this machine. Prints what the script says.
upload() { # [change]: lost = a file is missing on GitHub, other = a file there is another one
  rm -rf "$W/github" "$W/rel" "$W/calls"
  mkdir "$W/github" "$W/rel"
  echo node >"$W/rel/kinherd-node-linux-amd64"
  echo '#!/bin/sh' >"$W/rel/install.sh"
  cp "$W"/rel/* "$W/github/"
  (cd "$W/github" && shasum -a 256 -- * >SHA256SUMS)
  echo apk >"$W/rel/app-litert2-release.apk"
  (cd "$W/rel" && shasum -a 256 -- * >SHA256SUMS)
  case ${1:-} in lost) rm "$W/github/install.sh" ;; other) echo other >"$W/github/install.sh" ;; esac
  PATH=$W/bin:$PATH bash "$here/release-to-hub.sh" --no-push --upload-github --dir "$W/rel" --version-code 1 --key "$W/test.key" node-v0.0.1 2>&1
}
if out=$(upload); then
  calls=$(tr '\n' ' ' <"$W/calls")
  [ "$calls" = "upload SHA256SUMS upload release.json upload app-litert2-release.apk upload SHA256SUMS.sig download github " ] ||
    { echo "FAIL: upload order: $calls"; fail=1; }
  diff -r "$W/rel" "$W/github" || { echo "FAIL: GitHub does not have the signed set"; fail=1; }
else
  echo "FAIL: --upload-github: $out"; fail=1
fi
out=$(BREAK=app-litert2-release.apk upload) && { echo "FAIL: a failed upload was not noticed"; fail=1; }
[[ $out == *"app-litert2-release.apk failed"* && ! -e $W/github/SHA256SUMS.sig ]] ||
  { echo "FAIL: signature uploaded after a failed upload: $out"; fail=1; }
for change in lost other; do
  out=$(upload $change) && { echo "FAIL: GitHub has a $change file and the script did not notice"; fail=1; }
  [[ $out == *"is not the signed set"* ]] || { echo "FAIL: $change file on GitHub: $out"; fail=1; }
done

# The last line names an address the next node can reach: localhost is the other end of a tunnel.
mkdir "$W/nobuild" "$W/ready"
printf '#!/bin/sh\nprintf "#!/bin/sh\\n" >"$3"; chmod +x "$3"\n' >"$W/nobuild/go" # a kinherd that does nothing
chmod +x "$W/nobuild/go"
echo '{}' >"$W/ready/release.json"
(cd "$W/ready" && shasum -a 256 release.json >SHA256SUMS)
for hub in http://localhost:8080 http://127.0.0.1:8080/ "http://[::1]:8080" https://hub.example; do
  out=$(PATH=$W/nobuild:$PATH bash "$here/release-to-hub.sh" --hub "$hub" --dir "$W/ready" --key "$W/test.key" node-v0.0.1 2>&1)
  case $hub in https://hub.example) want="curl -fsSL https://hub.example/install.sh" ;; *) want="curl -fsSL <address of your hub>/install.sh" ;; esac
  [[ $out == *"$want"* ]] || { echo "FAIL: last line after a push to $hub: $out"; fail=1; }
done

[ $fail = 0 ] && echo "release-to-hub_test: ok"
exit $fail
