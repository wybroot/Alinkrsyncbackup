#!/usr/bin/env bash
# Build a local-files preview image using the host's Linux glibc runtime.
set -euo pipefail
cd "$(dirname "$0")/../.."
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
root=$stage/rootfs
mkdir -p "$root"/{etc,usr/bin,bin}
CGO_ENABLED=1 go build -tags api_only -trimpath -o "$root/usr/bin/alinkbackup" ./cmd/alinkbackup
install -m 755 /usr/bin/rsync "$root/usr/bin/rsync"
install -m 755 /bin/sh "$root/bin/sh"
for program in "$root"/usr/bin/* "$root/bin/sh"; do
    ldd "$program" > "$stage/libs"
    if grep -q 'not found' "$stage/libs"; then
        cat "$stage/libs" >&2
        exit 1
    fi
    while read -r lib; do
        install -Dm755 "$lib" "$root$lib"
    done < <(awk '$2 == "=>" && $3 ~ /^\// {print $3} $1 ~ /^\// {print $1}' "$stage/libs")
done
mkdir -p "$root/usr/share"
cp -a /usr/share/zoneinfo "$root/usr/share/zoneinfo"
printf 'alink:x:41808:41808:Alink preview:/data:/sbin/nologin\n' > "$root/etc/passwd"
printf 'alink:x:41808:\n' > "$root/etc/group"
chmod -R a+rX "$root"
docker build --network none -f deploy/docker/api.Dockerfile -t alinkbackup-api:preview "$stage"
