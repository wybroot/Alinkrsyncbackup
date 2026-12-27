# Disposable GitHub-hosted Ubuntu VM only. Both services are loopback-only.
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
protocol=$1
base=$(mktemp -d)
mnt="$base/mount"
mkdir "$mnt" "$base/export" "$base/other"
chmod 711 "$base"
sudo apt-get update -qq
sudo apt-get install -y rsync
case "$protocol" in
  nfs)
    sudo apt-get install -y nfs-kernel-server nfs-common
    sudo systemctl start nfs-server
    for dir in export other; do
      sudo exportfs -i -o rw,sync,no_subtree_check,root_squash "127.0.0.1:$base/$dir"
    done
    share="127.0.0.1:$base/export"
    other="127.0.0.1:$base/other"
    options=(-t nfs -o vers=4.2,proto=tcp)
    ;;
  smb)
    sudo apt-get install -y samba cifs-utils
    sudo systemctl stop smbd nmbd
    cat >"$base/smb.conf" <<EOF
[global]
interfaces = lo
bind interfaces only = yes
smb ports = 445
map to guest = Bad User
[export]
path = $base/export
force user = $(id -un)
guest ok = yes
read only = no
[other]
path = $base/other
force user = $(id -un)
guest ok = yes
read only = no
EOF
    sudo smbd -D -s "$base/smb.conf"
    share="//127.0.0.1/export"
    other="//127.0.0.1/other"
    options=(-t cifs -o "vers=3.1.1,guest,username=fixture,uid=$(id -u),gid=$(id -g),cache=none")
    ;;
  *) exit 2 ;;
esac
mount_share() {
  for attempt in {1..10}; do
    if sudo mount "${options[@]}" "$1" "$mnt"; then return; fi
    sleep 1
  done
  return 1
}
trap 'if mountpoint -q "$mnt"; then sudo umount "$mnt"; fi' EXIT
export MOUNT="$mnt" SHARE="$share"
mount_share "$share"
python3 -B .github/ci/nas.py publish "$base"
sudo umount "$mnt"
python3 -B .github/ci/nas.py reject "$base"
mount_share "$other"
python3 -B .github/ci/nas.py reject "$base"
sudo umount "$mnt"
mount_share "$share"
python3 -B .github/ci/nas.py restore "$base"
