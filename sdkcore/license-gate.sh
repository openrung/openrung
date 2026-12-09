#!/bin/sh
# SPDX-License-Identifier: MPL-2.0
#
# License gate for binaries that link sdkcore.
#
# sdkcore is embedded in applications under any license, so nothing with a
# strong copyleft license may end up in a build of it. This script lists the
# modules a package links, for every platform the SDK ships on, and fails when
#
#   - any module under github.com/sagernet/ is linked. Released Xray-core
#     links one from its core dial path; the fork named in sdkcore/go.mod
#     removes it. A replace directive does not reach the consumers of a
#     module, so a build that forgets to repeat it links the module again,
#     and this is where that is caught.
#   - any module is linked that is not in the reviewed list beside this
#     script (linked-modules.txt), or in an extra list passed on the command
#     line.
#
# Usage: license-gate.sh [module-dir [package [extra-list ...]]]
#
# With no arguments it checks sdkcore's own headless host. Another module
# that links sdkcore passes its own directory and package, and a list of the
# modules it adds.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
dir=${1:-$here}
package=${2:-./cmd/sdkclient}
if [ $# -ge 2 ]; then shift 2; else shift $#; fi

# Target platforms. cgo is on for the ones Go cannot link without it;
# listing packages needs no C toolchain.
platforms="android/arm64/0 android/arm/1 ios/arm64/1 linux/amd64/0 linux/arm64/0 darwin/arm64/0"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

main=$(cd "$dir" && go list -m)
: > "$work/linked"
for platform in $platforms; do
  goos=${platform%%/*}
  rest=${platform#*/}
  goarch=${rest%%/*}
  cgo=${rest#*/}
  if ! (cd "$dir" && GOOS=$goos GOARCH=$goarch CGO_ENABLED=$cgo \
      go list -deps -f '{{with .Module}}{{.Path}}{{end}}' "$package") > "$work/one" 2> "$work/err"; then
    echo "license gate: cannot list the modules of $package for $goos/$goarch:" >&2
    cat "$work/err" >&2
    exit 1
  fi
  cat "$work/one" >> "$work/linked"
done
sort -u "$work/linked" | grep -v -x -F "$main" | sed '/^$/d' > "$work/modules"
if [ ! -s "$work/modules" ]; then
  echo "license gate: $package links no modules at all; that cannot be right" >&2
  exit 1
fi

for list in "$here/linked-modules.txt" "$@"; do
  sed -e 's/#.*//' -e '/^[[:space:]]*$/d' "$list" | awk '{print $1}'
done | sort -u > "$work/reviewed"

status=0
if grep '^github\.com/sagernet/' "$work/modules" > "$work/forbidden"; then
  echo "license gate: $package links a module that must never be linked:" >&2
  sed 's/^/  /' "$work/forbidden" >&2
  echo "The main module must carry sdkcore's replace directive for github.com/xtls/xray-core (see sdkcore/go.mod)." >&2
  status=1
fi
if grep -v '^github\.com/sagernet/' "$work/modules" | grep -v -x -F -f "$work/reviewed" > "$work/unreviewed"; then
  echo "license gate: $package links modules that are not in the reviewed list:" >&2
  sed 's/^/  /' "$work/unreviewed" >&2
  echo "Check each one's license, then add it to sdkcore/linked-modules.txt and THIRD_PARTY_NOTICES.md." >&2
  status=1
fi
if [ "$status" -eq 0 ]; then
  echo "license gate: $package links $(wc -l < "$work/modules" | tr -d ' ') modules besides $main, all reviewed"
fi
exit $status
