#!/usr/bin/env python3
"""
Build an ota_unpack-compatible ota.bin installer container for P301201 Pet Camera.

Container layout verified against stock /mnt/mtd/ota_unpack:
  [0x00 .. 0x44]  69-byte global header (total_file_len at 0x20 u32LE, num_extra_blocks=0 at 0x44)
  [0x45 .. 0x88]  68-byte entry #1 header: imgname="ota", imgmd5=<32 hex>, imglen=<u32LE>
  [0x89 .. ...]   ota_install.sh (padded so payload.zip data begins at an exact 4096-byte boundary!)
  [entry #2 hdr]  68-byte entry #2 header: imgname="payload.zip", imgmd5=<32 hex>, imglen=<u32LE>
  [aligned 4096]  payload.zip (contains ONLY open-source files: boot.sh, prudynt.cfg, prudynt.zip, p301d.zip, dropbear.zip)
"""

import hashlib
import os
import struct
import subprocess
import sys
import zipfile

ROOT_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BUILD_DIR = os.path.join(ROOT_DIR, "build")
ROOTFS_DIR = os.path.join(ROOT_DIR, "rootfs")
SCRIPTS_DIR = os.path.join(ROOT_DIR, "scripts")

GLOBAL_HDR_LEN = 0x45  # 69 bytes
ENTRY_HDR_LEN = 0x44   # 68 bytes
ALIGN = 4096


def md5_hex(data: bytes) -> str:
    return hashlib.md5(data).hexdigest()


def ensure_prudynt() -> str:
    prudynt_out = os.path.join(BUILD_DIR, "prudynt")
    if os.path.isfile(prudynt_out) and os.path.getsize(prudynt_out) > 1_000_000:
        # Verify existing build/prudynt actually carries the SDK 1.1.5 patched ioctl (0x3C05C060 at 0xD2338)
        with open(prudynt_out, "rb") as f:
            f.seek(0xD2338)
            insn = struct.unpack("<I", f.read(4))[0]
        if insn == 0x3C05C060:
            return prudynt_out
        print("Existing build/prudynt is unpatched or outdated, re-patching...")
    local_orig = os.path.join(ROOT_DIR, "third_party", "prudynt-T31-static")
    cmd = [sys.executable, os.path.join(SCRIPTS_DIR, "patch_prudynt.py"), prudynt_out]
    if os.path.isfile(local_orig):
        cmd.append(local_orig)
    subprocess.check_call(cmd)
    return prudynt_out


def build_payload_zip() -> bytes:
    prudynt_path = ensure_prudynt()
    prudynt_zip = os.path.join(BUILD_DIR, "prudynt.zip")
    with zipfile.ZipFile(prudynt_zip, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as pzf:
        pzi = zipfile.ZipInfo("prudynt")
        pzi.compress_type = zipfile.ZIP_DEFLATED
        pzi.external_attr = 0o755 << 16
        pzf.writestr(pzi, open(prudynt_path, "rb").read())

    required = [
        (os.path.join(ROOTFS_DIR, "boot.sh"), "boot.sh"),
        (os.path.join(ROOTFS_DIR, "prudynt.cfg"), "prudynt.cfg"),
        (prudynt_zip, "prudynt.zip"),
        (os.path.join(BUILD_DIR, "p301d.zip"), "p301d.zip"),
        (os.path.join(BUILD_DIR, "dropbear.zip"), "dropbear.zip"),
    ]
    for src, name in required:
        if not os.path.isfile(src):
            raise FileNotFoundError(
                f"Missing required build artifact: {src}\n"
                "Build p301d.zip and dropbear.zip first (see README.md)."
            )

    payload_zip_path = os.path.join(BUILD_DIR, "payload.zip")
    with zipfile.ZipFile(payload_zip_path, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=9) as zf:
        for src, arcname in required:
            raw = open(src, "rb").read()
            if arcname in ("boot.sh", "prudynt.cfg"):
                raw = raw.replace(b"\r\n", b"\n")
            zi = zipfile.ZipInfo(arcname)
            zi.compress_type = zipfile.ZIP_STORED if arcname.endswith(".zip") else zipfile.ZIP_DEFLATED
            zi.external_attr = 0o755 << 16 if arcname == "boot.sh" else 0o644 << 16
            zf.writestr(zi, raw)

    data = open(payload_zip_path, "rb").read()
    os.remove(payload_zip_path)
    return data


def pack_entry_header(name: str, data: bytes) -> bytes:
    name_b = name.encode("ascii")[:31].ljust(32, b"\x00")
    md5_b = md5_hex(data).encode("ascii")  # 32 ASCII hex bytes
    return name_b + md5_b + struct.pack("<I", len(data))


def build_ota_bin(out_path: str) -> tuple[str, int]:
    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)
    payload = build_payload_zip()
    payload_md5 = md5_hex(payload)

    tmpl = open(os.path.join(SCRIPTS_DIR, "ota_install.sh"), "r", encoding="utf-8").read().replace("\r\n", "\n")

    # Compute 4096-byte aligned payload offset so BusyBox dd uses fast `bs=4096 skip=N`
    # Layout: GLOBAL_HDR_LEN (69) + ENTRY1_HDR (68) + len(ota_sh) + ENTRY2_HDR (68) == skip_blocks * 4096
    fixed_overhead = GLOBAL_HDR_LEN + ENTRY_HDR_LEN + ENTRY_HDR_LEN  # 205 bytes

    # Reserve enough blocks (typically 2 or 3 blocks = 8192 or 12288 bytes)
    skip_blocks = 3
    script_text = (
        tmpl.replace("__PAYLOAD_SKIP_4K__", str(skip_blocks))
        .replace("__PAYLOAD_SIZE__", str(len(payload)))
        .replace("__PAYLOAD_MD5__", payload_md5)
    )
    script_bytes = script_text.encode("utf-8")
    while fixed_overhead + len(script_bytes) > skip_blocks * ALIGN:
        skip_blocks += 1
        script_text = (
            tmpl.replace("__PAYLOAD_SKIP_4K__", str(skip_blocks))
            .replace("__PAYLOAD_SIZE__", str(len(payload)))
            .replace("__PAYLOAD_MD5__", payload_md5)
        )
        script_bytes = script_text.encode("utf-8")

    pad_len = skip_blocks * ALIGN - (fixed_overhead + len(script_bytes))
    # Pad with valid shell comment bytes so /tmp/ota stays clean ASCII shell
    if pad_len > 0:
        pad = (b"\n# " + b"." * max(0, pad_len - 4) + b"\n")[:pad_len]
        if len(pad) < pad_len:
            pad += b" " * (pad_len - len(pad))
        script_bytes += pad

    assert fixed_overhead + len(script_bytes) == skip_blocks * ALIGN

    entry1_hdr = pack_entry_header("ota", script_bytes)
    entry2_hdr = pack_entry_header("payload.zip", payload)
    total_len = GLOBAL_HDR_LEN + len(entry1_hdr) + len(script_bytes) + len(entry2_hdr) + len(payload)

    # 69-byte global header (total_file_len at 0x20, num_extra_blocks=0 at 0x44)
    global_hdr = bytearray(GLOBAL_HDR_LEN)
    global_hdr[0:16] = b"OPEN_P301201_OTA"
    struct.pack_into("<I", global_hdr, 0x20, total_len)
    global_hdr[0x44] = 0

    ota_data = bytes(global_hdr) + entry1_hdr + script_bytes + entry2_hdr + payload
    assert len(ota_data) == total_len

    with open(out_path, "wb") as f:
        f.write(ota_data)

    ota_md5 = md5_hex(ota_data)
    print(f"Built {out_path}")
    print(f"  Total size : {total_len:,} bytes ({total_len / 1024 / 1024:.2f} MiB)")
    print(f"  Payload    : {len(payload):,} bytes @ offset {skip_blocks * ALIGN} (skip={skip_blocks}*4096), MD5={payload_md5}")
    print(f"  ota.bin MD5: {ota_md5}")
    return ota_md5, total_len


if __name__ == "__main__":
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.join(BUILD_DIR, "ota.bin")
    build_ota_bin(out)
