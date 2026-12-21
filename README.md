# open-p301201

<p align="center">
  <img src="docs/product.png" alt="P301201 treat-tossing pet camera" width="320" />
</p>

Local open-source firmware for `P301201` treat-tossing pet cameras (manufactured by Shenzhen Aoni and sold under several white-label brands). It runs entirely on your local network with no vendor cloud or mobile app.

It installs alongside the factory firmware without overwriting it, so you can switch back to stock at any time.

## Stock firmware vs. open-p301201

<p align="center">
  <img src="docs/screenshots/stock-vs-open-p301201.png" alt="Comparison table: stock firmware vs. open-p301201" width="100%" />
</p>

## Screenshots

<table align="center">
  <tr>
    <td align="center" valign="top" width="50%">
      <img src="docs/screenshots/mobile-camera.png" alt="Open-P301201 Mobile Camera View" width="360" /><br />
      <sub><b>Camera:</b> Live View, Treats &amp; PTZ</sub>
    </td>
    <td align="center" valign="top" width="50%">
      <img src="docs/screenshots/mobile-settings.png" alt="Open-P301201 Mobile Settings View" width="360" /><br />
      <sub><b>Settings:</b> ESPHome, SSH, Bark &amp; OTA</sub>
    </td>
  </tr>
  <tr>
    <td align="center" valign="top" width="50%">
      <img src="docs/screenshots/mobile-throw-sheet.png" alt="Open-P301201 Multi-Treat Throw Settings" width="360" /><br />
      <sub><b>Multi-Throw:</b> Random Pan &amp; Delay</sub>
    </td>
    <td align="center" valign="top" width="50%">
      <img src="docs/screenshots/mobile-audio-sheet.png" alt="Open-P301201 Audio &amp; Call Sound Sheet" width="360" /><br />
      <sub><b>Audio:</b> Built-in &amp; Custom Sounds</sub>
    </td>
  </tr>
</table>

## What it does

- **Home Assistant auto-discovery (no MQTT required):** Built-in encrypted ESPHome integration. Home Assistant detects **Open-P301201 Pet Camera** automatically and adds 27 entities (treat launcher, treat count, random multi-throw pan & delay settings, pan controls, call sound, pre-throw chime, bark detection & counter, night vision, status LED, food lid and lens cover sensors, ambient light, daily counters, and last throw status). Optional MQTT is also included for Node-RED, Jeedom, or custom setups.
- **Local video and two-way audio:** 1080p HD and 360p RTSP streams at 25 FPS with live microphone audio and speaker talkback for **go2rtc** and Home Assistant WebRTC, plus a live preview in the browser.
- **Treat launcher, random pan, and custom sounds:** Toss 1 to 5 treats with a safety check that blocks throws when the food lid is open. Optional random pan spreads multi-treat throws across a configurable angle (returning to the starting position) with a fixed or random delay (0–30 s) between treats, live progress, and 1-click cancel. Includes 6 built-in call sounds that can play before each throw, plus support for uploading your own audio clip (MP3, WAV, M4A, or OGG) or recording a 4-second clip directly from the camera's microphone.
- **Local bark detection:** Optional on-device bark detector (automatically paused during call sounds, treat throws, and camera panning), exposed in Home Assistant with a daily counter and adjustable sensitivity (low / medium / high).
- **Web interface:** Password-protected, mobile-friendly dashboard for live view, horizontal pan control (0–270°), treat throwing, sound management, night vision (Auto / Day / Night), status LED, network & security settings, and 1-click firmware updates.
- **Reversible and local-only:** Revert to factory firmware from the Web UI or by holding the rear reset button for 12 seconds (holding for 5–9 seconds resets only the Web UI password). The camera makes no cloud calls; the only optional outbound request is time sync at startup.

## Installation

> **Warning:** Modifying your device is at your own risk. The installer writes to the camera's unused secondary slot and leaves the factory firmware untouched so you can roll back anytime.

### QR code install (recommended, no disassembly)

The stock camera accepts a local update via QR code, so you don't need to open the case or compile anything:

1. Download `ota.bin` and `install_qr.py` from the latest **GitHub Release** into the same folder.
2. Run the script on a computer connected to the same Wi-Fi network (2.4 GHz or 5 GHz; standard Python 3, no extra packages needed; allow incoming port `8000` in your firewall):
   ```bash
   python3 install_qr.py
   ```
   > **Why does this run a local server?** The factory firmware cannot download files over HTTPS directly from GitHub, so the script serves the update over your local network while the camera verifies its integrity.
   >
   > **Wi-Fi spaces note:** The factory installer does not support spaces in the Wi-Fi name (SSID) or password. If yours has spaces, use a temporary phone hotspot without spaces for the install, then switch to your main network in the Web UI (`http://<camera-ip>:8080/`).
3. Put the camera in pairing mode by holding the rear reset button for about 5 seconds until you hear the pairing prompt.
4. Hold the QR code (shown in your browser at `http://127.0.0.1:8000/` or in the terminal) 15–25 cm in front of the lens.
5. Wait for the LED sequence to finish:
   - **Slow blue blink:** connecting to Wi-Fi
   - **Fast blue blink:** downloading the update from your computer
   - **Blue/red alternating:** verifying and installing `open-p301201`
   - **5 blue blinks and reboot:** done
6. Open `http://<camera-ip>:8080/` and set your admin password on the first-time setup screen. This unlocks the interface and automatically secures video streaming and Home Assistant. Then check **Home Assistant → Settings → Devices & Services**.

### Updating later

Once `open-p301201` is installed, you don't need QR codes for updates. Open `http://<camera-ip>:8080/` → **Settings → Updates (OTA)** and click **Check**. Your browser fetches the latest release from GitHub and uploads it to the camera over your local network (the camera itself never contacts GitHub). You can also upload a local update file manually.

## Home Assistant setup

### Controls and sensors (ESPHome)

1. Go to **Settings → Devices & Services** in Home Assistant.
2. **Open-P301201 Pet Camera** shows up under **Discovered (ESPHome)**. Click **Configure** and paste the encryption key from the camera Web UI (**Settings → MQTT & Home Assistant**).
   *(Manual fallback: Integrations → ESPHome → `<camera-ip>`, port `6053`, with your encryption key.)*

### Live video and two-way audio (`go2rtc`)

Copy the RTSP stream URLs from **Settings → RTSP video streams** into `go2rtc.yaml`:

```yaml
streams:
  open_p301201:
    - rtsp://<user>:<pass>@<camera-ip>:554/ch0
  open_p301201_sub:
    - rtsp://<user>:<pass>@<camera-ip>:554/ch1
```

Then add a [WebRTC Camera](https://github.com/AlexxIT/WebRTC) card to your dashboard for `< 0.3s` live video with microphone and speaker support:

```yaml
type: custom:webrtc-camera
url: open_p301201
media: video,audio,microphone
```

## Rolling back to stock firmware

- **Web UI:** Open **Settings → Maintenance** and hold **Restore stock firmware** for 2 seconds.
- **Reset button:** Hold the rear reset button for at least 12 seconds, then release.

## Supported hardware and security notes

Verified on Shenzhen Aoni `P301201` pet cameras (Ingenic T31N, GC2053 sensor, RTL8733BU Wi-Fi). Detailed hardware specs, pinout, flash layout, and MCU protocol documentation are in [docs/HARDWARE.md](docs/HARDWARE.md) and [docs/MCU_PROTOCOL.md](docs/MCU_PROTOCOL.md).

Keep the camera on a trusted local network (or IoT VLAN) and never expose it to the internet. On first setup, setting your admin password automatically locks down the Web UI, RTSP video streams, and Home Assistant connection. Optional SSH access can be configured under **Settings → Security & SSH access** (with a hold-to-confirm button to disable legacy Telnet once SSH is set up). If you forget your Web UI password, hold the rear reset button for 5–9 seconds to reset it without losing your Wi-Fi settings or custom sounds.

## Advanced: building from source & manual install

<details>
<summary>Build instructions (Go 1.22+, Linux/WSL)</summary>

1. Build `p301d` and `p301-cli`:
   ```bash
   go test -v ./...
   GOARCH=386 go test -v ./...
   GOOS=linux GOARCH=mipsle GOMIPS=softfloat CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.fwVersion=v1.0.0" -o build/p301d ./cmd/p301d
   GOOS=linux GOARCH=mipsle GOMIPS=softfloat CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/p301-cli ./cmd/p301-cli
   python3 -c "import zipfile; z=zipfile.ZipFile('build/p301d.zip','w',zipfile.ZIP_DEFLATED,compresslevel=9); z.write('build/p301d','p301d'); z.close()"
   ```
2. Patch `prudynt-T31-static` (SDK 1.1.6 → 1.1.5 ABI):
   ```bash
   python3 scripts/patch_prudynt.py build/prudynt
   ```
   The script only accepts the pinned upstream build (`d33928a`, SHA-256 checked). Upstream republishes under a moving `release` tag, so the script falls back to this repository's own mirror (release tagged `prudynt-d33928a`, asset `prudynt-T31-static`) or to `$PRUDYNT_URL`.
3. Build static Dropbear SSH (Linux or WSL):
   ```bash
   bash scripts/build_dropbear.sh build
   ```
4. Assemble `build/ota.bin` (also runs automatically in GitHub Actions on `v*` tags):
   ```bash
   python3 scripts/build_ota.py
   ```

</details>

<details>
<summary>Manual installation via UART or SPI flash</summary>

1. Get a root shell via UART (`/dev/ttyS1`, `115200 8N1`, see [docs/HARDWARE.md](docs/HARDWARE.md)) or by patching an SPI backup of `mtd5`.
2. Save your working `wpa_supplicant.conf` to `/mnt/conf/wpa_supplicant.conf`.
3. Format `/dev/mtd4` (`flash_eraseall -j /dev/mtd4`), mount `/dev/mtdblock4` (JFFS2), and create symlinks to the read-only `mtd3` mount (`/tmp/stock`): `ln -s /tmp/stock/modules modules`, `ln -s /tmp/stock/snd snd`, `ln -s /tmp/stock/gpiotool gpiotool`, and `ln -s /tmp/stock/webrtc_profile.ini webrtc_profile.ini`.
4. Copy `rootfs/boot.sh`, `rootfs/prudynt.cfg`, `build/prudynt.zip`, `build/p301d.zip`, and `build/dropbear.zip` into `mtd4`, then run `chmod +x boot.sh`.
5. Switch the active slot to `mtd4` and reboot:
   ```sh
   echo /dev/mtdblock4 > /mnt/conf/appfs_partition_name.conf
   sync && reboot
   ```
6. Open `http://<camera-ip>:8080/`, configure your SSH password or public key, test `ssh root@<camera-ip>`, and hold **Disable Telnet**.

</details>

## License and no-blobs policy

This repository contains no proprietary vendor binaries. Your camera's original drivers, tuning files, and factory sounds stay untouched on read-only `mtd3` (mounted at `/tmp/stock` on boot).

- **open-p301201:** MIT License (pure Go; only `golang.org/x/crypto` for ChaCha20-Poly1305 and PBKDF2).
- **prudynt-t** (video & audio streaming): GPLv3, from [gtxaspec/prudynt-t](https://github.com/gtxaspec/prudynt-t), patched for compatibility with this camera's SDK.
- **Dropbear SSH:** MIT License, built from upstream source.
