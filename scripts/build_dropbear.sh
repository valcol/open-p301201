#!/usr/bin/env bash
# Reproducible cross-build of minimal static Dropbear SSH (dropbear + dropbearkey + scp)
# for Ingenic T31N (MIPS32r1 Little-Endian, soft-float, Linux 3.10.14)
set -euo pipefail

OUT_DIR="${1:-$(pwd)/build}"
WORK_DIR="${HOME}/t31-dropbear-build"
DROPBEAR_VER="2024.86"
DROPBEAR_SHA256="e78936dffc395f2e0db099321d6be659190966b99712b55c530dd0a1822e0a5e"
TOOLCHAIN_URL="https://musl.cc/mipsel-linux-muslsf-cross.tgz"
TOOLCHAIN_SHA256="a61c3bbf9fbb0be80fe2abdb4ea8b6f5afdf664b5b4104a3784a326270905216"
DROPBEAR_URL="https://matt.ucc.asn.au/dropbear/releases/dropbear-${DROPBEAR_VER}.tar.bz2"

mkdir -p "${WORK_DIR}/tools" "${OUT_DIR}"
OUT_DIR="$(cd "${OUT_DIR}" && pwd)"   # absolute: we cd into WORK_DIR below
cd "${WORK_DIR}"

# 1. Ensure GNU make is available (without requiring sudo)
if ! command -v make >/dev/null 2>&1; then
    if [ ! -x "${WORK_DIR}/tools/usr/bin/make" ]; then
        echo "[1/4] Fetching GNU make locally..."
        (cd "${WORK_DIR}/tools" && apt-get download make && dpkg-deb -x make_*.deb .)
    fi
    export PATH="${WORK_DIR}/tools/usr/bin:${PATH}"
fi

# 2. Download & unpack musl.cc MIPS32 LE soft-float cross-compiler
if [ ! -x "${WORK_DIR}/mipsel-linux-muslsf-cross/bin/mipsel-linux-muslsf-gcc" ]; then
    # TOOLCHAIN_TGZ: optional path to a pre-downloaded tarball (CI uses the
    # repo's toolchain-mirror release because musl.cc blocks GitHub runners).
    if [ -n "${TOOLCHAIN_TGZ:-}" ] && [ -f "${TOOLCHAIN_TGZ}" ]; then
        echo "[2/4] Using pre-downloaded toolchain: ${TOOLCHAIN_TGZ}"
        cp "${TOOLCHAIN_TGZ}" toolchain.tgz
    else
        echo "[2/4] Downloading mipsel-linux-muslsf-cross toolchain..."
        curl -fL --retry 3 --connect-timeout 30 -o toolchain.tgz "${TOOLCHAIN_URL}"
    fi
    echo "${TOOLCHAIN_SHA256}  toolchain.tgz" | sha256sum -c -
    tar -xzf toolchain.tgz
    rm -f toolchain.tgz
fi
export PATH="${WORK_DIR}/mipsel-linux-muslsf-cross/bin:${PATH}"

# 3. Download & unpack Dropbear source (via python3 tarfile so bzip2 binary isn't required)
if [ ! -d "${WORK_DIR}/dropbear-${DROPBEAR_VER}" ]; then
    echo "[3/4] Downloading & verifying Dropbear ${DROPBEAR_VER}..."
    curl -fL --retry 3 -o "dropbear-${DROPBEAR_VER}.tar.bz2" "${DROPBEAR_URL}"
    echo "${DROPBEAR_SHA256}  dropbear-${DROPBEAR_VER}.tar.bz2" | sha256sum -c -
    python3 -c "import sys, tarfile; tarfile.open(sys.argv[1], 'r:bz2').extractall('.')" "dropbear-${DROPBEAR_VER}.tar.bz2"
    rm -f "dropbear-${DROPBEAR_VER}.tar.bz2"
fi

cd "${WORK_DIR}/dropbear-${DROPBEAR_VER}"

# Minimal size-optimized options for T31N flash budget (~200-260 KB raw, ~120 KB on JFFS2)
cat > localoptions.h <<'EOF'
#define DROPBEAR_SVR_PASSWORD_AUTH 1
#define DROPBEAR_SVR_PUBKEY_AUTH 1
#define DROPBEAR_SVR_PAM_AUTH 0
#define DROPBEAR_CLI_PASSWORD_AUTH 0
#define DROPBEAR_CLI_PUBKEY_AUTH 0
#define DROPBEAR_X11FWD 0
#define DROPBEAR_SVR_AGENTFWD 0
#define DROPBEAR_CLI_AGENTFWD 0
#define DROPBEAR_SVR_LOCALTCPFWD 1
#define DROPBEAR_SVR_REMOTETCPFWD 0
#define DROPBEAR_AES128 1
#define DROPBEAR_AES256 1
#define DROPBEAR_CHACHA20POLY1305 1
#define DROPBEAR_3DES 0
#define DROPBEAR_ENABLE_CBC_MODE 0
#define DROPBEAR_SHA1_HMAC 0
#define DROPBEAR_SHA1_96_HMAC 0
#define DROPBEAR_SHA2_256_HMAC 1
#define DROPBEAR_RSA 1
#define DROPBEAR_DSS 0
#define DROPBEAR_ECDSA 1
#define DROPBEAR_ED25519 1
#define DROPBEAR_DH_GROUP1 0
#define DROPBEAR_DH_GROUP14_SHA1 0
#define DROPBEAR_DH_GROUP14_SHA256 1
#define DROPBEAR_CURVE25519 1
#define DROPBEAR_SMALL_CODE 1
#define DROPBEAR_SFTPSERVER 0
#define DROPBEAR_PATH_SSH_PROGRAM "/tmp/dropbear/ssh"
#define DEFAULT_PATH "/mnt/net_tool:/mnt/mtd:/bin:/sbin:/usr/bin:/usr/sbin"
EOF

echo "[4/4] Configuring & building static dropbearmulti (MIPS32r1 LE softfloat)..."
make distclean >/dev/null 2>&1 || true

CC="mipsel-linux-muslsf-gcc" \
AR="mipsel-linux-muslsf-ar" \
RANLIB="mipsel-linux-muslsf-ranlib" \
STRIP="mipsel-linux-muslsf-strip" \
CFLAGS="-march=mips32 -msoft-float -Os -ffunction-sections -fdata-sections" \
LDFLAGS="-static -Wl,--gc-sections" \
./configure \
    --host=mipsel-linux-musl \
    --disable-zlib \
    --disable-lastlog \
    --disable-utmp \
    --disable-utmpx \
    --disable-wtmp \
    --disable-wtmpx \
    --disable-loginfunc \
    --disable-pututline \
    --disable-pututxline \
    --disable-harden \
    --enable-static

make -j"$(nproc)" PROGRAMS="dropbear dropbearkey scp" MULTI=1 STATIC=1
mipsel-linux-muslsf-strip -s dropbearmulti

cp dropbearmulti "${OUT_DIR}/dropbearmulti"
python3 - "${OUT_DIR}" <<'PY'
import os, sys, zipfile
out_dir = sys.argv[1]
raw = os.path.join(out_dir, "dropbearmulti")
zp = os.path.join(out_dir, "dropbear.zip")
with zipfile.ZipFile(zp, "w", zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    z.write(raw, "dropbearmulti")
print("dropbearmulti raw:", os.path.getsize(raw), "zip:", os.path.getsize(zp))
PY
echo "DONE: ${OUT_DIR}/dropbearmulti"
