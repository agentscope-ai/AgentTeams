#!/usr/bin/env bash
# Compare the plugin paths persisted by a previous embedded install with the
# candidate image. Running the gateway is unnecessary for this filesystem check.
set -euo pipefail

previous=${1:?Pass the previous and candidate embedded image names}
candidate=${2:?Pass the candidate embedded image name}

list_plugins() {
    docker run --rm --network none --entrypoint sh "$1" -ec '
        cd /usr/share/nginx/html/plugins
        find . -type f -name plugin.wasm -size +0c
    ' | LC_ALL=C sort
}

old_paths=$(list_plugins "$previous")
new_paths=$(list_plugins "$candidate")
test -n "$old_paths"
missing=$(LC_ALL=C comm -23 <(printf '%s\n' "$old_paths") <(printf '%s\n' "$new_paths"))
if [[ -n "$missing" ]]; then
    printf 'Missing Higress plugin paths in %s\n%s\n' "$candidate" "$missing" >&2
    exit 1
fi
