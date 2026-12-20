#!/usr/bin/env python3
"""
Screwdriver-free QR Code Installer for P301201 Pet Camera.

Starts a local HTTP server serving build/ota.bin and displays the exact JSON QR code
expected by stock /mnt/mtd/ipc_app (auto_wifi_pair_proc -> /mnt/mtd/http_ota.sh):
    {"ota":{"ssid":"...","pass":"...","url":"http://<LAN_IP>:8000/ota.bin","md5":"..."}}

Zero external Python packages required (includes a pure-Python ISO 18004 QR encoder
with both terminal Unicode rendering and a local browser SVG page).
"""

import argparse
import getpass
import hashlib
import html
import http.server
import json
import os
import socket
import sys
import threading
import webbrowser

ROOT_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def find_default_ota() -> str:
    for cand in (
        os.path.join(os.getcwd(), "ota.bin"),
        os.path.join(os.path.dirname(os.path.abspath(__file__)), "ota.bin"),
        os.path.join(ROOT_DIR, "build", "ota.bin"),
    ):
        if os.path.isfile(cand):
            return cand
    return os.path.join(os.getcwd(), "ota.bin")

# --- Pure-Python ISO 18004 QR Code Encoder (Byte mode, ECC Level L, Versions 1..12) ---

# (total_codewords, ec_per_block, g1_blocks, g1_data, g2_blocks, g2_data)
_QR_SPEC_L = {
    1:  (26,  7,  1, 19,  0,  0),
    2:  (44,  10, 1, 34,  0,  0),
    3:  (70,  15, 1, 55,  0,  0),
    4:  (100, 20, 1, 80,  0,  0),
    5:  (134, 26, 1, 108, 0,  0),
    6:  (172, 18, 2, 68,  0,  0),
    7:  (196, 20, 2, 78,  0,  0),
    8:  (242, 24, 2, 97,  0,  0),
    9:  (292, 30, 2, 116, 0,  0),
    10: (346, 18, 2, 68,  2, 69),
    11: (404, 20, 4, 81,  0,  0),
    12: (466, 24, 2, 92,  2, 93),
}

_ALIGN_COORDS = {
    1: [], 2: [6, 18], 3: [6, 22], 4: [6, 26], 5: [6, 30], 6: [6, 34],
    7: [6, 22, 38], 8: [6, 24, 42], 9: [6, 26, 46], 10: [6, 28, 50],
    11: [6, 30, 54], 12: [6, 32, 58],
}


def _gf_mul(a: int, b: int) -> int:
    r = 0
    for _ in range(8):
        if b & 1:
            r ^= a
        hi = a & 0x80
        a = (a << 1) & 0xFF
        if hi:
            a ^= 0x1D
        b >>= 1
    return r


def _rs_gen_poly(degree: int) -> list[int]:
    poly = [1]
    root = 1
    for _ in range(degree):
        nxt = [0] * (len(poly) + 1)
        for i, c in enumerate(poly):
            nxt[i] ^= c
            nxt[i + 1] ^= _gf_mul(c, root)
        poly = nxt
        root = _gf_mul(root, 2)
    return poly


def _rs_remainder(data: list[int], ec_len: int) -> list[int]:
    gen = _rs_gen_poly(ec_len)
    rem = [0] * ec_len
    for b in data:
        factor = b ^ rem[0]
        rem = rem[1:] + [0]
        for i in range(ec_len):
            rem[i] ^= _gf_mul(gen[i + 1], factor)
    return rem


def _bch_format(mask: int) -> int:
    # ECC Level L = 01 (2 bits), mask = 3 bits
    data = (0b01 << 3) | mask
    rem = data << 10
    for i in range(14, 9, -1):
        if rem & (1 << i):
            rem ^= 0x537 << (i - 10)
    return ((data << 10) | rem) ^ 0x5412


def _bch_version(ver: int) -> int:
    rem = ver << 12
    for i in range(17, 11, -1):
        if rem & (1 << i):
            rem ^= 0x1F25 << (i - 12)
    return (ver << 12) | rem


def qr_encode_matrix(text: str) -> list[list[bool]]:
    raw = text.encode("utf-8")
    ver = None
    for v in range(1, 13):
        _, _, g1b, g1d, g2b, g2d = _QR_SPEC_L[v]
        cap_bytes = g1b * g1d + g2b * g2d
        cnt_bits = 8 if v <= 9 else 16
        if (4 + cnt_bits + len(raw) * 8) <= cap_bytes * 8:
            ver = v
            break
    if ver is None:
        raise ValueError("Payload too long for QR Version 1..12")

    _, ec_len, g1b, g1d, g2b, g2d = _QR_SPEC_L[ver]
    cap_bytes = g1b * g1d + g2b * g2d
    cnt_bits = 8 if ver <= 9 else 16

    # Build data bit stream
    bits: list[int] = []

    def push_bits(val: int, n: int):
        for i in range(n - 1, -1, -1):
            bits.append((val >> i) & 1)

    push_bits(0b0100, 4)  # Byte mode
    push_bits(len(raw), cnt_bits)
    for b in raw:
        push_bits(b, 8)
    # Terminator (up to 4 zero bits)
    term = min(4, cap_bytes * 8 - len(bits))
    push_bits(0, term)
    while len(bits) % 8 != 0:
        bits.append(0)
    codewords = [
        sum(bits[i + j] << (7 - j) for j in range(8))
        for i in range(0, len(bits), 8)
    ]
    pad_cycle = [0xEC, 0x11]
    idx = 0
    while len(codewords) < cap_bytes:
        codewords.append(pad_cycle[idx % 2])
        idx += 1

    # Split into RS blocks & interleave
    data_blocks, ec_blocks = [], []
    off = 0
    for _ in range(g1b):
        blk = codewords[off : off + g1d]
        off += g1d
        data_blocks.append(blk)
        ec_blocks.append(_rs_remainder(blk, ec_len))
    for _ in range(g2b):
        blk = codewords[off : off + g2d]
        off += g2d
        data_blocks.append(blk)
        ec_blocks.append(_rs_remainder(blk, ec_len))

    final_cw: list[int] = []
    max_d = max(len(b) for b in data_blocks)
    for i in range(max_d):
        for b in data_blocks:
            if i < len(b):
                final_cw.append(b[i])
    for i in range(ec_len):
        for b in ec_blocks:
            final_cw.append(b[i])

    # Create module grid
    size = 17 + 4 * ver
    grid: list[list[bool]] = [[False] * size for _ in range(size)]
    func: list[list[bool]] = [[False] * size for _ in range(size)]

    def set_func(r: int, c: int, val: bool):
        if 0 <= r < size and 0 <= c < size:
            grid[r][c] = val
            func[r][c] = True

    # Finder patterns + separators
    for fr, fc in [(0, 0), (0, size - 7), (size - 7, 0)]:
        for dr in range(-1, 8):
            for dc in range(-1, 8):
                r, c = fr + dr, fc + dc
                if 0 <= r < size and 0 <= c < size:
                    in_outer = 0 <= dr <= 6 and 0 <= dc <= 6
                    on_border = dr in (0, 6) or dc in (0, 6)
                    in_center = 2 <= dr <= 4 and 2 <= dc <= 4
                    set_func(r, c, in_outer and (on_border or in_center))

    # Timing patterns
    for i in range(8, size - 8):
        set_func(6, i, i % 2 == 0)
        set_func(i, 6, i % 2 == 0)

    # Alignment patterns
    coords = _ALIGN_COORDS[ver]
    for ar in coords:
        for ac in coords:
            if func[ar][ac]:
                continue
            for dr in range(-2, 3):
                for dc in range(-2, 3):
                    set_func(ar + dr, ac + dc, max(abs(dr), abs(dc)) != 1)

    # Reserve format info & dark module
    for i in range(9):
        if i != 6:
            set_func(8, i, False)
            set_func(i, 8, False)
    for i in range(8):
        set_func(8, size - 1 - i, False)
        set_func(size - 1 - i, 8, False)
    set_func(size - 8, 8, True)  # dark module

    # Version info (V >= 7)
    if ver >= 7:
        vbits = _bch_version(ver)
        for i in range(18):
            bit = bool((vbits >> i) & 1)
            a, b = size - 11 + (i % 3), i // 3
            set_func(a, b, bit)
            set_func(b, a, bit)

    # Place data bits in upward/downward 2-column zigzag
    data_bits = [(cw >> b) & 1 for cw in final_cw for b in range(7, -1, -1)]
    bi = 0
    upward = True
    c = size - 1
    while c > 0:
        if c == 6:
            c -= 1
        rows = range(size - 1, -1, -1) if upward else range(size)
        for r in rows:
            for dc in (0, -1):
                cc = c + dc
                if not func[r][cc]:
                    bit = bool(data_bits[bi]) if bi < len(data_bits) else False
                    grid[r][cc] = bit
                    bi += 1
        upward = not upward
        c -= 2

    # Choose best mask (0..7) by minimal penalty score
    mask_fns = [
        lambda r, c: (r + c) % 2 == 0,
        lambda r, c: r % 2 == 0,
        lambda r, c: c % 3 == 0,
        lambda r, c: (r + c) % 3 == 0,
        lambda r, c: ((r // 2) + (c // 3)) % 2 == 0,
        lambda r, c: (r * c) % 2 + (r * c) % 3 == 0,
        lambda r, c: ((r * c) % 2 + (r * c) % 3) % 2 == 0,
        lambda r, c: ((r + c) % 2 + (r * c) % 3) % 2 == 0,
    ]

    def apply_format(mat: list[list[bool]], mask_id: int):
        fb = _bch_format(mask_id)
        for i in range(6):
            mat[8][i] = bool((fb >> (14 - i)) & 1)
        mat[8][7] = bool((fb >> 8) & 1)
        mat[8][8] = bool((fb >> 7) & 1)
        mat[7][8] = bool((fb >> 6) & 1)
        for i in range(6):
            mat[5 - i][8] = bool((fb >> (5 - i)) & 1)
        for i in range(8):
            mat[8][size - 1 - i] = bool((fb >> i) & 1)
        for i in range(7):
            mat[size - 1 - i][8] = bool((fb >> (14 - i)) & 1)

    def penalty(mat: list[list[bool]]) -> int:
        score = 0
        # Run lengths in rows & cols
        for line in mat + [[mat[r][c] for r in range(size)] for c in range(size)]:
            run = 1
            for i in range(1, size):
                if line[i] == line[i - 1]:
                    run += 1
                else:
                    if run >= 5:
                        score += 3 + (run - 5)
                    run = 1
            if run >= 5:
                score += 3 + (run - 5)
        # 2x2 blocks
        for r in range(size - 1):
            for c in range(size - 1):
                v = mat[r][c]
                if mat[r][c + 1] == v and mat[r + 1][c] == v and mat[r + 1][c + 1] == v:
                    score += 3
        # Dark ratio balance
        dark = sum(1 for row in mat for v in row if v)
        score += abs(dark * 100 // (size * size) - 50) // 5 * 10
        return score

    best_mat, best_score = None, 10**9
    for m_id, mfn in enumerate(mask_fns):
        cand = [
            [grid[r][c] ^ (mfn(r, c) if not func[r][c] else False) for c in range(size)]
            for r in range(size)
        ]
        apply_format(cand, m_id)
        sc = penalty(cand)
        if sc < best_score:
            best_score = sc
            best_mat = cand

    return best_mat


def render_qr_svg(mat: list[list[bool]], scale: int = 8, border: int = 4) -> str:
    n = len(mat)
    dim = (n + 2 * border) * scale
    rects = []
    for r, row in enumerate(mat):
        for c, val in enumerate(row):
            if val:
                rects.append(f'<rect x="{(c + border) * scale}" y="{(r + border) * scale}" width="{scale}" height="{scale}"/>')
    return (
        f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {dim} {dim}" width="{dim}" height="{dim}">'
        f'<rect width="100%" height="100%" fill="#ffffff"/>'
        f'<g fill="#000000">{"".join(rects)}</g></svg>'
    )


def render_qr_terminal(mat: list[list[bool]], border: int = 2) -> str:
    n = len(mat)
    full = [[False] * (n + 2 * border) for _ in range(border)]
    for row in mat:
        full.append([False] * border + row + [False] * border)
    full.extend([[False] * (n + 2 * border) for _ in range(border)])
    if len(full) % 2 == 1:
        full.append([False] * len(full[0]))
    lines = []
    for r in range(0, len(full), 2):
        line = []
        for c in range(len(full[0])):
            top, bot = full[r][c], full[r + 1][c]
            # Inverted for dark terminal background (white quiet zone = █)
            if not top and not bot:
                line.append("\u2588")
            elif not top and bot:
                line.append("\u2580")
            elif top and not bot:
                line.append("\u2584")
            else:
                line.append(" ")
        lines.append("".join(line))
    return "\n".join(lines)


def detect_lan_ip() -> str:
    try:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.connect(("8.8.8.8", 80))
        ip = s.getsockname()[0]
        s.close()
        return ip
    except Exception:
        return "192.168.1.100"


def main():
    ap = argparse.ArgumentParser(description="Open-P301201 Pet Camera QR Code Local Firmware Installer")
    ap.add_argument("--ota", default=find_default_ota(), help="Path to ota.bin (auto-detects ./ota.bin or build/ota.bin)")
    ap.add_argument("--ip", default=None, help="PC LAN IPv4 address reachable by the camera")
    ap.add_argument("--port", type=int, default=8000, help="Local HTTP port (default: 8000)")
    ap.add_argument("--ssid", default=None, help="Wi-Fi SSID (2.4 / 5 GHz, no spaces)")
    ap.add_argument("--pass", dest="psk", default=None, help="Wi-Fi password (no spaces)")
    ap.add_argument("--no-browser", action="store_true", help="Do not auto-open browser QR page")
    args = ap.parse_args()

    if not os.path.isfile(args.ota):
        print(f"ERROR: {args.ota} not found. Run `python3 scripts/build_ota.py` first.", file=sys.stderr)
        sys.exit(1)

    ota_bytes = open(args.ota, "rb").read()
    ota_md5 = hashlib.md5(ota_bytes).hexdigest()
    lan_ip = args.ip or detect_lan_ip()

    print("=== Open-P301201 Pet Camera — Screwdriver-Free QR Installer ===")
    print(f"Package : {args.ota} ({len(ota_bytes):,} bytes, MD5={ota_md5})")
    print(f"LAN IP  : {lan_ip}:{args.port}")
    print()

    ssid = args.ssid or input("Wi-Fi SSID (2.4 / 5 GHz, no spaces): ").strip()
    psk = args.psk if args.psk is not None else getpass.getpass("Wi-Fi password (no spaces): ").strip()

    bad_chars = set("\"'`$\\;&|<>")
    if not ssid or any(c.isspace() or c in bad_chars for c in ssid) or any(c.isspace() or c in bad_chars for c in psk):
        print(
            "\nERROR: Stock /mnt/mtd/http_ota.sh does not safely support whitespace or shell\n"
            "metacharacters (\" ' ` $ \\ ; & | < >) in SSID or password.\n"
            "Tip: Use a temporary mobile hotspot with simple characters, then switch to your\n"
            "main Wi-Fi from the local Web UI (http://<camera-ip>:8080/) right after installation.",
            file=sys.stderr,
        )
        sys.exit(1)

    ota_url = f"http://{lan_ip}:{args.port}/ota.bin"
    payload_json = json.dumps(
        {"ota": {"ssid": ssid, "pass": psk, "url": ota_url, "md5": ota_md5}},
        separators=(",", ":"),
    )
    mat = qr_encode_matrix(payload_json)
    svg = render_qr_svg(mat, scale=8, border=4)

    html_page = f"""<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Open-P301201 QR Installer</title>
<style>
body{{margin:0;background:#111820;color:#e6edf3;font:15px/1.5 system-ui,sans-serif;display:grid;place-items:center;min-height:100vh;padding:24px}}
.card{{background:#182026;border:1px solid #2d3640;border-radius:14px;padding:24px;max-width:520px;text-align:center}}
.qr{{background:#fff;padding:16px;border-radius:12px;display:inline-block;margin:16px 0}}
code{{background:#0d1117;padding:2px 6px;border-radius:4px;font-size:13px}}
ol{{text-align:left;color:#cdd9e5}}
</style></head><body><div class="card">
<h2>Open-P301201 Pet Camera — QR Installer</h2>
<div class="qr">{svg}</div>
<ol>
<li>Put the stock camera into <strong>pairing mode</strong> (hold rear reset button ~5 s until prompt).</li>
<li>Hold this QR code 15–25 cm in front of the lens.</li>
<li>LED status: slow blue blink (Wi-Fi) &rarr; fast blue blink (downloading <code>ota.bin</code>) &rarr; blue/red alternating (installing to <code>mtd4</code>) &rarr; 5&times; blue blink &amp; reboot.</li>
<li>Open <code>http://&lt;camera-ip&gt;:8080/</code> or check Home Assistant Auto-Discovery!</li>
</ol>
<p style="font-size:12px;color:#8b949e">Serving <code>{html.escape(ota_url)}</code> ({len(ota_bytes):,} bytes)</p>
</div></body></html>""".encode("utf-8")

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/ota.bin":
                print(f"\n>>> Camera connected from {self.client_address[0]} — sending ota.bin ({len(ota_bytes):,} bytes)...")
                self.send_response(200)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(len(ota_bytes)))
                self.end_headers()
                self.wfile.write(ota_bytes)
                print(">>> ota.bin download COMPLETE! Watch camera LEDs (installing to mtd4, ~20-30s)...")
            elif self.path in ("/", "/index.html"):
                # Restrict QR page (which embeds Wi-Fi credentials) strictly to localhost!
                if self.client_address[0] not in ("127.0.0.1", "::1"):
                    self.send_error(403, "QR page is only accessible from localhost")
                    return
                self.send_response(200)
                self.send_header("Content-Type", "text/html; charset=utf-8")
                self.send_header("Content-Length", str(len(html_page)))
                self.end_headers()
                self.wfile.write(html_page)
            else:
                self.send_error(404)

        def log_message(self, fmt, *a):
            pass

    srv = http.server.ThreadingHTTPServer(("0.0.0.0", args.port), Handler)
    print("\nScan this QR code with the camera in pairing mode:\n")
    print(render_qr_terminal(mat))
    print(f"\nHigh-res QR page : http://127.0.0.1:{args.port}/")
    print(f"Camera OTA URL   : {ota_url}")
    print("Keep this window open until the camera finishes downloading & reboots. (Ctrl+C to stop)\n")

    if not args.no_browser:
        threading.Timer(0.5, lambda: webbrowser.open(f"http://127.0.0.1:{args.port}/")).start()

    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        print("\nStopped.")
        srv.server_close()


if __name__ == "__main__":
    main()
