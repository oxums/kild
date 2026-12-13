#!/bin/sh
# Runs v/btrfs conformance on a throwaway loop-mounted btrfs image, as root:
#   wsl -d Ubuntu -u root -- sh plugins/volume/btrfs/testdata/wsl-conformance.sh
# Needs bin/linux/kild (GOOS=linux GOARCH=amd64 go build -o bin/linux/kild-storage ./cmd/kild);
# also runs bin/linux/btrfs.test if present (go test -c -o bin/linux/kild-storage-btrfs.test ./plugins/volume/btrfs).
# Everything it makes is prefixed kild-storage-* and removed on exit, even on failure.
set -u
REPO=$(cd "$(dirname "$0")/../../../.." && pwd)
KILD=$REPO/bin/linux/kild-storage
TEST=$REPO/bin/linux/kild-storage-btrfs.test
IMG_DIR=/var/lib/kild-storage-vol
IMG=$IMG_DIR/btrfs.img
MNT=/mnt/kild-storage-btrfs
LOOP=""

cleanup() {
	if mountpoint -q "$MNT"; then umount "$MNT" || umount -l "$MNT"; fi
	if [ -n "$LOOP" ]; then losetup -d "$LOOP"; fi # only the device this run attached
	rm -f "$IMG"
	rmdir "$MNT" "$IMG_DIR" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

command -v mkfs.btrfs >/dev/null || { echo "mkfs.btrfs missing: sudo apt-get install -y btrfs-progs"; exit 2; }
[ -x "$KILD" ] || [ -x "$TEST" ] || { echo "$KILD missing: GOOS=linux GOARCH=amd64 go build -o bin/linux/kild-storage ./cmd/kild"; exit 2; }
if mountpoint -q "$MNT" || [ -e "$IMG" ]; then echo "$MNT or $IMG exists from an earlier run: remove it first"; exit 2; fi

set -e
mkdir -p "$IMG_DIR" "$MNT"
truncate -s 2G "$IMG"
mkfs.btrfs -q "$IMG"
LOOP=$(losetup --find --show "$IMG")
mount "$LOOP" "$MNT"
echo "btrfs image on $LOOP mounted at $MNT"
set +e

status=0
if [ -x "$KILD" ]; then
	echo "== kild conformance v/btrfs, quotas off"
	"$KILD" conformance --kind volume --config "{\"root\":\"$MNT/quotas-off\"}" v/btrfs || status=1
	echo "== kild conformance v/btrfs, quotas on"
	"$KILD" conformance --kind volume --config "{\"root\":\"$MNT/quotas-on\",\"enableQuotas\":true}" v/btrfs || status=1
fi
if [ -x "$TEST" ]; then
	echo "== go test (both quota modes)"
	KILD_TEST_BTRFS_ROOT=$MNT/gotest "$TEST" -test.v -test.run TestConformance || status=1
fi
echo "== qgroups left on the image"
btrfs qgroup show --raw "$MNT" 2>&1 | tail -5
exit $status
