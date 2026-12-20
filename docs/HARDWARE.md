# Hardware Reference — P301201 Pet Camera

## Overview

| Component | Specification |
|---|---|
| OEM / Model | Shenzhen Aoni `P301201` (`product_id=450010100`, white-label treat-tossing pet camera) |
| Main SoC | Ingenic **T31N** (MIPS32r1 Little-Endian, soft-float, 64 MiB DRAM: `47M` OS + `17M` RMEM) |
| SPI NOR Flash | 16 MiB (`XM25QH128D`, JEDEC `20 40 18`) |
| Image Sensor | GalaxyCore **GC2053** (`1920×1080` / 2 MP native max — often marketed as "3K" on retail listings; I2C0 `0x37`, reset `PA18`) |
| Wi-Fi Module | Realtek **RTL8733BU** USB (`8733bu.ko`, dual-band 2.4 & 5 GHz 802.11a/b/g/n 1×1 20 MHz, power enable `PB30`) |
| Companion MCU | Telink **`E95KJ62-MAIN`** on `/dev/ttyS0` (115200 8N1 raw, handles PTZ pan 0–270°, treat thrower, food cover sensor, BLE-Mesh) |
| Audio Codec | Ingenic T31 internal codec (`audio.ko` V20, `/dev/dsp`, speaker amp `PB31`) |
| microSD Slot | **None** (not populated on PCB) |

---

## SPI NOR Flash Partition Map (`16 MiB`)

| Partition | Name | Offset | Size | Filesystem | Local Firmware Role |
|---|---|---|---|---|---|
| `mtd0` | `boot` | `0x000000` | `256 KiB` (`0x040000`) | U-Boot 2013.07 | **Untouched** |
| `mtd1` | `kernel` | `0x040000` | `1,920 KiB` (`0x1E0000`) | Linux 3.10.14 uImage | **Untouched** |
| `mtd2` | `root` | `0x220000` | `3,456 KiB` (`0x360000`) | SquashFS (BusyBox) | **Untouched** |
| `mtd3` | `appfs` | `0x580000` | `5,120 KiB` (`0x500000`) | SquashFS (Stock firmware) | **Untouched (instant factory rollback)** |
| `mtd4` | `appfsbak` | `0xA80000` | `5,120 KiB` (`0x500000`) | **JFFS2 R/W** | **Local de-clouded firmware slot** |
| `mtd5` | `conf` | `0xF80000` | `512 KiB` (`0x080000`) | **JFFS2 R/W** | Persistent config, Wi-Fi, SSH keys, custom sounds |

`/mnt/conf/appfs_partition_name.conf` selects which slot mounts on `/mnt/mtd` at boot (`/dev/mtdblock3` = stock, `/dev/mtdblock4` = local firmware).

---

## Verified GPIO & ADC Pinout

| Linux GPIO | T31 Pin | Direction | Active | Function |
|---|---|---|---|---|
| `6` | `PA06` | Input | Low | Physical reset / treat button (short press = throw 1 treat, ≥12s hold = rollback to `mtd3`) |
| `7` | `PA07` | Output | High | Telink MCU hardware reset |
| `8` | `PA08` | Output | High | Status LED 0 |
| `9` | `PA09` | Output | High | Status LED (Blue) |
| `16` | `PA16` | Output | High | Wi-Fi / OTA LED B |
| `17` | `PA17` | Output | High | Status LED (Red, used for OTA status/error) |
| `18` | `PA18` | Output | — | GC2053 sensor reset |
| `49` | `PB17` | Output | 150 ms pulse | IR-Cut filter H-bridge (+) — Day mode |
| `50` | `PB18` | Output | 150 ms pulse | IR-Cut filter H-bridge (−) — Night mode |
| `53` | `PB21` | Input (pull-up) | Low | Magnetic lens cover Hall sensor (`gpiotool B 21 up input`) |
| `57` | `PB25` | Output | High | IR LEDs enable |
| `62` | `PB30` | Output | High | RTL8733BU Wi-Fi power |
| `63` | `PB31` | Output | High | Speaker amplifier enable (`audio.ko spk_gpio=63 spk_level=1`) |
| SARADC Ch0 | `/dev/jz_adc_aux_0` | Analog | — | Ambient light sensor (`<= 300` night, `>= 900` day) |

---

## Debug UART (`/dev/ttyS1`)

- **Settings**: `115200 8N1`, no flow control, **3.3 V logic only** (never connect VCC when powered by USB/adapter).
- **Root login**: `root` (empty password on stock SquashFS until Dropbear `/mnt/conf/shadow` is configured).
- **Watchdog warning (on stock `mtd3`)**: When stopping stock `ipc_app`, disarm `/dev/watchdog` immediately:
  ```sh
  killall -9 ipc_app; echo -V > /dev/watchdog
  ```
