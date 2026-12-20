#!/usr/bin/env python3
"""
Download upstream Thingino prudynt-T31-static (GPLv3) and apply the Ingenic IMP
SDK 1.1.6 -> 1.1.5 struct frame_image_format ABI compatibility patch required
by the stock Open-P301201 Pet Camera tx-isp-t31.ko kernel module.

Technical background:
- Stock tx-isp-t31.ko expects SDK 1.1.5 ioctl VIDIOC_S_FMT = 0xC06056C3 (96-byte struct).
- prudynt-T31-static is linked against SDK 1.1.6 ioctl = 0xC07056C3 (112-byte struct),
  which inserted 16 bytes after `colorspace`, shifting `crop`, `scaler`, `rate_bits`,
  `rate_mask`, and `fcrop` by +0x10.
- Patching the ioctl upper immediate (0xc070 -> 0xc060) and shifting the 15 stack store
  instructions targeting $sp+0x74..$sp+0xac down by -0x10 restores full 25 FPS 1080p + 360p
  HW scaling with zero kernel module modification.
"""

import hashlib
import os
import struct
import sys
import urllib.request

# Upstream publishes prudynt-T31-static under a *moving* "release" tag, so its content changes
# with every upstream build and stops matching EXPECTED_ORIG_SHA256. Sources are tried in order:
#   1. $PRUDYNT_URL (explicit override)
#   2. this project's own pinned mirror: a GitHub release tagged MIRROR_TAG on $GITHUB_REPOSITORY
#   3. upstream (only works while upstream still serves the d33928a build)
# Every candidate is checked against EXPECTED_ORIG_SHA256; a mismatch moves on to the next one.
UPSTREAM_URL = "https://github.com/gtxaspec/prudynt-t/releases/download/release/prudynt-T31-static"
MIRROR_TAG = "prudynt-d33928a"
EXPECTED_ORIG_SHA256 = "b6e423e097c23618b48c6ada5db312e6a5c3b53e26805e6552f0d494bf698959"
EXPECTED_PATCHED_SHA256 = "6162bc760a7cc2e82ba81522ee2a968cd67dcbb4855657111a5a9edf003f6775"

# Exact MIPS32 LE instruction offsets in prudynt-T31-static (Apr 25 2025, d33928a)
IOCTL_LUI_OFF = 0xD2338
STACK_STORE_RANGE = (0xD22A4, 0xD2334)  # inclusive start, exclusive end


def patch_binary(data: bytearray) -> int:
    # 1. Verify and patch `lui $a1, 0xc070` (0x3c05c070) -> `lui $a1, 0xc060` (0x3c05c060)
    insn = struct.unpack_from("<I", data, IOCTL_LUI_OFF)[0]
    if insn != 0x3C05C070:
        raise RuntimeError(
            f"Unexpected instruction at 0x{IOCTL_LUI_OFF:x}: 0x{insn:08x} "
            "(expected lui $a1, 0xc070 = 0x3c05c070). Check prudynt binary version."
        )
    struct.pack_into("<I", data, IOCTL_LUI_OFF, 0x3C05C060)

    # 2. Shift every sw/sb $reg, imm($sp) in [0xD22A4..0xD2330] with imm in 0x74..0xAC by -0x10
    patched = 0
    for off in range(STACK_STORE_RANGE[0], STACK_STORE_RANGE[1], 4):
        w = struct.unpack_from("<I", data, off)[0]
        op = (w >> 26) & 0x3F
        rs = (w >> 21) & 0x1F
        imm = w & 0xFFFF
        # op 0x2b = sw, 0x28 = sb; rs 29 = $sp
        if op in (0x2B, 0x28) and rs == 29 and 0x74 <= imm <= 0xAC:
            new_w = (w & 0xFFFF0000) | (imm - 0x10)
            struct.pack_into("<I", data, off, new_w)
            patched += 1

    if patched != 15:
        raise RuntimeError(f"Expected 15 stack store offsets to patch, patched {patched}")
    return patched


def candidate_urls():
    urls = []
    if os.environ.get("PRUDYNT_URL"):
        urls.append(os.environ["PRUDYNT_URL"])
    repo = os.environ.get("GITHUB_REPOSITORY")
    if repo:
        urls.append(f"https://github.com/{repo}/releases/download/{MIRROR_TAG}/prudynt-T31-static")
    urls.append(UPSTREAM_URL)
    return urls


def download_verified():
    errors = []
    for url in candidate_urls():
        print(f"Downloading {url} ...")
        try:
            data = urllib.request.urlopen(url, timeout=120).read()
        except Exception as e:  # noqa: BLE001 - try the next source
            errors.append(f"{url}: {e}")
            continue
        sha = hashlib.sha256(data).hexdigest()
        if sha == EXPECTED_ORIG_SHA256:
            return bytearray(data)
        errors.append(f"{url}: SHA-256 {sha} (expected {EXPECTED_ORIG_SHA256})")
    raise RuntimeError(
        "No source served the pinned prudynt-T31-static (d33928a):\n  " + "\n  ".join(errors) +
        f"\nPublish the original binary as asset 'prudynt-T31-static' of a release tagged "
        f"'{MIRROR_TAG}' on this repository, or set PRUDYNT_URL."
    )


def main():
    out_path = sys.argv[1] if len(sys.argv) > 1 else os.path.join("build", "prudynt")
    src_path = sys.argv[2] if len(sys.argv) > 2 else None

    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)
    if src_path:
        raw = bytearray(open(src_path, "rb").read())
    else:
        raw = download_verified()

    orig_sha = hashlib.sha256(raw).hexdigest()
    print(f"Input size: {len(raw)} bytes, SHA-256: {orig_sha}")
    if orig_sha != EXPECTED_ORIG_SHA256:
        raise RuntimeError(
            f"SHA-256 mismatch for prudynt-T31-static!\n"
            f"  Got     : {orig_sha}\n"
            f"  Expected: {EXPECTED_ORIG_SHA256}\n"
            "Refusing to patch an unverified binary."
        )
    count = patch_binary(raw)
    out_sha = hashlib.sha256(raw).hexdigest()
    if out_sha != EXPECTED_PATCHED_SHA256:
        raise RuntimeError(f"Unexpected patched SHA-256: {out_sha}")
    with open(out_path, "wb") as f:
        f.write(raw)
    os.chmod(out_path, 0o755)
    print(f"Patched ioctl + {count} struct offsets -> {out_path}")
    print(f"Output SHA-256: {out_sha}")


if __name__ == "__main__":
    main()
