#!/bin/sh
# P301201 Pet Camera — Safe A/B Local Firmware Installer
# Executed by stock /mnt/mtd/http_ota.sh as: ./ota ota.bin
# Supports: ./ota ota.bin --dry-run (validates package & hardware without touching flash)

set -u

OTA_BIN="${1:-/tmp/ota.bin}"
DRY_RUN=0
if [ "${2:-}" = "--dry-run" ]; then
    DRY_RUN=1
fi

# Injected by scripts/build_ota.py
PAYLOAD_SKIP_4K=__PAYLOAD_SKIP_4K__
PAYLOAD_SIZE=__PAYLOAD_SIZE__
PAYLOAD_MD5="__PAYLOAD_MD5__"

LED_BLUE=9
LED_RED=17

log() {
    echo "[p301-ota] $*"
}

fail() {
    log "ERROR: $*"
    # Solid red LED on failure
    echo 0 > /sys/class/gpio/gpio${LED_BLUE}/value 2>/dev/null
    echo 1 > /sys/class/gpio/gpio${LED_RED}/value 2>/dev/null
    exit 1
}

log "Starting Open-P301201 Pet Camera local firmware installer (dry_run=${DRY_RUN})..."

# 1. Verify hardware partition layout (appfs=mtd3, appfsbak=mtd4, conf=mtd5)
grep -q '"appfs"' /proc/mtd || fail "mtd3 (appfs) not found in /proc/mtd - unsupported device"
grep -q '"appfsbak"' /proc/mtd || fail "mtd4 (appfsbak) not found in /proc/mtd - unsupported device"
grep -q '"conf"' /proc/mtd || fail "mtd5 (conf) not found in /proc/mtd - unsupported device"

# 2. Verify expected stock drivers & tools exist on current /mnt/mtd
for req in \
    /mnt/mtd/modules/sinfo.ko \
    /mnt/mtd/modules/tx-isp-t31.ko \
    /mnt/mtd/modules/audio.ko \
    /mnt/mtd/modules/avpu.ko \
    /mnt/mtd/modules/sensor_gc2053_t31.ko \
    /mnt/mtd/gpiotool
do
    [ -f "$req" ] || fail "Missing required vendor file: $req (is this a P301201 / GC2053?)"
done

# 3. Extract & verify payload.zip from ota.bin into RAM (/tmp)
[ -f "$OTA_BIN" ] || fail "OTA container not found: $OTA_BIN"

rm -rf /tmp/payload.zip /tmp/payload
log "Extracting payload.zip (skip=${PAYLOAD_SKIP_4K}*4096)..."
dd if="$OTA_BIN" of=/tmp/payload.zip bs=4096 skip="${PAYLOAD_SKIP_4K}" 2>/dev/null || fail "dd extraction failed"

ACTUAL_MD5=$(md5sum /tmp/payload.zip | awk '{print $1}')
if [ "$ACTUAL_MD5" != "$PAYLOAD_MD5" ]; then
    fail "payload.zip MD5 mismatch (got ${ACTUAL_MD5}, expected ${PAYLOAD_MD5})"
fi
log "payload.zip MD5 verified (${ACTUAL_MD5})"

mkdir -p /tmp/payload
unzip -o /tmp/payload.zip -d /tmp/payload >/dev/null || fail "unzip payload.zip failed"

for f in boot.sh prudynt.cfg prudynt.zip p301d.zip dropbear.zip; do
    [ -s "/tmp/payload/$f" ] || fail "Missing or empty payload file: $f"
done
log "All 5 open-source payload files verified in /tmp/payload"

if [ "$DRY_RUN" = "1" ]; then
    log "DRY-RUN PASSED: hardware checks, payload extraction, MD5, and unzip succeeded (no flash modified)."
    rm -rf /tmp/payload.zip /tmp/payload
    exit 0
fi

# 4. Preserve user's working Wi-Fi config from http_ota.sh -> /mnt/conf/wpa_supplicant.conf (atomic)
if [ -s /tmp/wpa_supplicant.conf ]; then
    cp /tmp/wpa_supplicant.conf /mnt/conf/wpa_supplicant.conf.tmp || fail "Failed staging wpa_supplicant.conf"
    chmod 600 /mnt/conf/wpa_supplicant.conf.tmp
    sync
    mv -f /mnt/conf/wpa_supplicant.conf.tmp /mnt/conf/wpa_supplicant.conf || fail "Failed saving wpa_supplicant.conf"
    log "Saved Wi-Fi credentials to /mnt/conf/wpa_supplicant.conf"
fi

# 5. Format & mount mtd4 (appfsbak, JFFS2 R/W) on /tmp/mtd4 (NEVER touch mtd0..mtd3!)
CUR_MTD=$(awk '$2=="/mnt/mtd"{print $1}' /proc/mounts | head -n 1)
if [ "$CUR_MTD" = "/dev/mtdblock4" ]; then
    fail "Already booted on /dev/mtdblock4; use the Web UI OTA updater instead"
fi

mkdir -p /tmp/mtd4
umount /tmp/mtd4 2>/dev/null || true

# Clean JFFS2 format on mtd4 reclaims 100% of the 5 MiB slot without GC fragmentation
if command -v flash_eraseall >/dev/null 2>&1; then
    log "Formatting /dev/mtd4 as clean JFFS2..."
    flash_eraseall -j /dev/mtd4 || fail "Failed to format /dev/mtd4 as JFFS2"
fi

mount -t jffs2 /dev/mtdblock4 /tmp/mtd4 || fail "Failed to mount /dev/mtdblock4 (JFFS2)"
log "Mounted /dev/mtdblock4 on /tmp/mtd4"

# 6. Ensure clean target directory on mtd4
rm -rf /tmp/mtd4/* /tmp/mtd4/.[!.]* 2>/dev/null || true

# 7. Symlink immutable stock drivers, tools & prompts from read-only mtd3 (/tmp/stock)
# Keeping vendor binaries on read-only SquashFS prevents JFFS2 corruption and frees ~1.6 MiB on mtd4.
ln -s /tmp/stock/modules /tmp/mtd4/modules || fail "Failed linking modules -> /tmp/stock/modules"
ln -s /tmp/stock/gpiotool /tmp/mtd4/gpiotool || fail "Failed linking gpiotool -> /tmp/stock/gpiotool"
ln -s /tmp/stock/snd /tmp/mtd4/snd || fail "Failed linking snd -> /tmp/stock/snd"
[ -f /mnt/mtd/webrtc_profile.ini ] && ln -s /tmp/stock/webrtc_profile.ini /tmp/mtd4/webrtc_profile.ini 2>/dev/null

# 8. Install open-source stack into mtd4
cp /tmp/payload/boot.sh /tmp/mtd4/boot.sh || fail "Failed writing boot.sh"
cp /tmp/payload/prudynt.cfg /tmp/mtd4/prudynt.cfg || fail "Failed writing prudynt.cfg"
cp /tmp/payload/prudynt.zip /tmp/mtd4/prudynt.zip || fail "Failed writing prudynt.zip"
cp /tmp/payload/p301d.zip /tmp/mtd4/p301d.zip || fail "Failed writing p301d.zip"
cp /tmp/payload/dropbear.zip /tmp/mtd4/dropbear.zip || fail "Failed writing dropbear.zip"
chmod +x /tmp/mtd4/boot.sh

# 9. Final integrity check on mtd4 before switching active slot
for req in boot.sh prudynt.cfg prudynt.zip p301d.zip dropbear.zip; do
    [ -s "/tmp/mtd4/$req" ] || fail "Post-copy verification failed: /tmp/mtd4/$req missing"
done
for lnk in modules gpiotool snd; do
    [ -L "/tmp/mtd4/$lnk" ] || fail "Post-copy verification failed: /tmp/mtd4/$lnk symlink missing"
done

sync
umount /tmp/mtd4 || fail "Failed unmounting /tmp/mtd4 cleanly"
rm -rf /tmp/payload.zip /tmp/payload

# 10. Switch A/B slot to /dev/mtdblock4 atomically (mtd3 stays 100% untouched for instant rollback)
echo "/dev/mtdblock4" > /mnt/conf/appfs_partition_name.conf.tmp || fail "Failed staging slot switch"
sync
mv -f /mnt/conf/appfs_partition_name.conf.tmp /mnt/conf/appfs_partition_name.conf || fail "Failed switching slot"
rm -f /mnt/conf/anc_ota.flag
sync

log "SUCCESS! Switched active slot to /dev/mtdblock4. Rebooting..."

# Blue blink x5 to signal completion
i=0
while [ $i -lt 5 ]; do
    echo 1 > /sys/class/gpio/gpio${LED_BLUE}/value 2>/dev/null
    echo 0 > /sys/class/gpio/gpio${LED_RED}/value 2>/dev/null
    sleep 1
    echo 0 > /sys/class/gpio/gpio${LED_BLUE}/value 2>/dev/null
    sleep 1
    i=$((i + 1))
done

reboot -f
exit 0
