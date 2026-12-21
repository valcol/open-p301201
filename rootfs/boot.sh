#!/bin/sh
export PATH=/mnt/net_tool:/tmp/stock:/mnt/mtd:/tmp/dropbear:$PATH
export LD_LIBRARY_PATH=/mnt/net_tool/lib:/tmp/stock/lib:/mnt/mtd/lib:/lib

# 0. Set sane fallback clock so prudynt starts immediately even offline
date -s "2026-01-01 00:00:00" 2>/dev/null

# 0b. Bind-mount persistent shadow & root SSH keys if present in /mnt/conf
if [ -f /mnt/conf/shadow ]; then
    mount --bind /mnt/conf/shadow /etc/shadow 2>/dev/null
fi
if [ -d /mnt/conf/root ]; then
    mount --bind /mnt/conf/root /root 2>/dev/null
fi

# 0c. Mount untouched stock SquashFS (mtd3) read-only so kernel drivers never live on writable JFFS2
mkdir -p /tmp/stock
if mount -t squashfs -o ro /dev/mtdblock3 /tmp/stock 2>/dev/null; then
    STOCK_DIR=/tmp/stock
else
    STOCK_DIR=/mnt/mtd
fi

# 1. Connect Wi-Fi using saved wpa_supplicant.conf
if [ -f /mnt/conf/wpa_supplicant.conf ]; then
    killall wpa_supplicant udhcpc 2>/dev/null
    ifconfig wlan0 down
    ifconfig wlan0 up
    wpa_supplicant -Dnl80211 -i wlan0 -c /mnt/conf/wpa_supplicant.conf &
    udhcpc -b -i wlan0 -x hostname:open-p301201 -x lease:300 -s /mnt/net_tool/udhcpc/default.script &
fi

# 2. Wait up to 20s for wlan0 to acquire IPv4 (BusyBox ifconfig compatible)
i=0
while [ $i -lt 20 ]; do
    IP=$(ifconfig wlan0 2>/dev/null | awk '/inet addr:/{print $2}')
    [ -n "$IP" ] && break
    sleep 1
    i=$((i + 1))
done

# 3. Add multicast route for mDNS (_esphomelib._tcp) & optional NTP sync (disable via /mnt/conf/no_ntp)
route add -net 224.0.0.0 netmask 240.0.0.0 dev wlan0 2>/dev/null
if [ ! -f /mnt/conf/no_ntp ]; then
    (ntpd -n -q -p pool.ntp.org 2>/dev/null) &
fi

# 4. Start Dropbear SSH (:22) BEFORE media modules so SSH stays reachable even if a driver fails
if [ -f /mnt/mtd/dropbear.zip ]; then
    mkdir -p /tmp/dropbear /mnt/conf/dropbear
    unzip -o /mnt/mtd/dropbear.zip -d /tmp/dropbear >/dev/null
    chmod +x /tmp/dropbear/dropbearmulti
    ln -sf /tmp/dropbear/dropbearmulti /tmp/dropbear/dropbear
    ln -sf /tmp/dropbear/dropbearmulti /tmp/dropbear/dropbearkey
    ln -sf /tmp/dropbear/dropbearmulti /tmp/dropbear/scp
    if [ ! -s /mnt/conf/dropbear/dropbear_ed25519_host_key ]; then
        rm -f /mnt/conf/dropbear/dropbear_ed25519_host_key.tmp
        /tmp/dropbear/dropbearkey -t ed25519 -f /mnt/conf/dropbear/dropbear_ed25519_host_key.tmp >/dev/null 2>&1 \
            && sync && mv -f /mnt/conf/dropbear/dropbear_ed25519_host_key.tmp /mnt/conf/dropbear/dropbear_ed25519_host_key
    fi
    /tmp/dropbear/dropbear -r /mnt/conf/dropbear/dropbear_ed25519_host_key -p 22
fi

# 5. Load T31 media kernel modules directly from read-only SquashFS (mtd3 -> /tmp/stock)
insmod ${STOCK_DIR}/modules/sinfo.ko pwdn_gpio=-1
echo 1 > /proc/jz/sinfo/info
insmod ${STOCK_DIR}/modules/tx-isp-t31.ko isp_clk=125000000 isp_ch0_pre_dequeue_time=14 isp_ch0_pre_dequeue_interrupt_process=0 isp_ch0_pre_dequeue_valid_lines=540 isp_memopt=1
insmod ${STOCK_DIR}/modules/audio.ko spk_gpio=63 spk_level=1
insmod ${STOCK_DIR}/modules/avpu.ko
insmod ${STOCK_DIR}/modules/sensor_gc2053_t31.ko

# 6. Configure physical magnetic lens cover switch (PB21 / gpio53) as input with pull-up
${STOCK_DIR}/gpiotool B 21 up input

# 7. Start prudynt (local RTSP 1080p + 360p H.264 + 2-way PCMU audio + 10fps JPEG)
ulimit -s 1024
if [ -f /mnt/mtd/prudynt.zip ]; then
    if unzip -o /mnt/mtd/prudynt.zip -d /tmp >/dev/null 2>&1 && [ -s /tmp/prudynt ]; then
        chmod +x /tmp/prudynt
        if [ -s /mnt/conf/prudynt.cfg ]; then
            ln -sf /mnt/conf/prudynt.cfg /tmp/prudynt.cfg
        else
            ln -sf /mnt/mtd/prudynt.cfg /tmp/prudynt.cfg
        fi
        /tmp/prudynt > /tmp/prudynt.log 2>&1 &
    fi
elif [ -x /mnt/mtd/prudynt ]; then
    if [ -s /mnt/conf/prudynt.cfg ]; then
        mount --bind /mnt/conf/prudynt.cfg /mnt/mtd/prudynt.cfg 2>/dev/null
    fi
    /mnt/mtd/prudynt > /tmp/prudynt.log 2>&1 &
fi

# 8. Unpack & start p301d with lightweight auto-respawn (skips while OTA replaces /tmp/p301d)
P301D_OK=0
if [ -f /mnt/mtd/p301d.zip ]; then
    if unzip -o /mnt/mtd/p301d.zip -d /tmp >/dev/null 2>&1 && [ -s /tmp/p301d ]; then
        chmod +x /tmp/p301d
        (
            while true; do
                if ! pidof p301d >/dev/null 2>&1; then
                    /tmp/p301d >> /tmp/p301d.log 2>&1
                fi
                sleep 2
            done
        ) &
        P301D_OK=1
    fi
fi

# 9. Failsafe physical reset button (PA6) rollback watcher if p301d failed to launch
if [ "$P301D_OK" = "0" ]; then
    (
        [ -d /sys/class/gpio/gpio6 ] || echo 6 > /sys/class/gpio/export 2>/dev/null
        echo in > /sys/class/gpio/gpio6/direction 2>/dev/null
        held=0
        while true; do
            if [ "$(cat /sys/class/gpio/gpio6/value 2>/dev/null)" = "0" ]; then
                held=$((held + 1))
                if [ $held -ge 12 ]; then
                    echo /dev/mtdblock3 > /mnt/conf/appfs_partition_name.conf
                    sync && reboot -f
                fi
            else
                held=0
            fi
            sleep 1
        done
    ) &
fi
