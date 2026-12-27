#!/bin/sh
# Download and extract the official Ceph binaries below /tmp/ceph (nothing is installed on the system).
# Usage: fetch_ceph.sh [target-dir]      default /tmp/ceph
# Result: <target>/{reef,squid,tentacle}/usr/{bin,lib}, <target>/deps/usr/lib  (see cephbin.py for LD_LIBRARY_PATH)
# Packages (sha256 in PROVENANCE.md):
#   reef     18.2.8  download.ceph.com/debian-reef     (jammy build; the only distribution published for reef 18.2.8 on download.ceph.com)
#   squid    19.2.8  download.ceph.com/debian-squid    (bookworm build)
#   tentacle 20.2.6  download.ceph.com/debian-tentacle (bookworm build)
# Extra run-time libraries that the host (Debian 13) lacks: libfmt8 and libthrift-0.16.0 (Ubuntu jammy, needed by reef), libthrift-0.17.0 (Debian bookworm, needed by squid/tentacle).
set -e
T=${1:-/tmp/ceph}; mkdir -p "$T/dl/deps" "$T/deps"
fetch() { rel=$1; ver=$2; dist=$3; mkdir -p "$T/dl/$rel" "$T/$rel"
  for p in ceph-base ceph-common librados2 libcephfs2 librbd1 libradosstriper1; do
    curl -sfL -o "$T/dl/$rel/${p}_${ver}${dist}_amd64.deb" "https://download.ceph.com/debian-$rel/pool/main/c/ceph/${p}_${ver}${dist}_amd64.deb" & done; wait
  for f in "$T/dl/$rel"/*.deb; do dpkg-deb -x "$f" "$T/$rel"; done; }
fetch reef 18.2.8-1 jammy
fetch squid 19.2.8-1 bookworm
fetch tentacle 20.2.6-1 bookworm
curl -sfL -o "$T/dl/deps/libthrift-0.16.0_0.16.0-2_amd64.deb" http://mirrors.kernel.org/ubuntu/pool/universe/t/thrift/libthrift-0.16.0_0.16.0-2_amd64.deb
curl -sfL -o "$T/dl/deps/libfmt8_8.1.1+ds1-2_amd64.deb"       http://mirrors.kernel.org/ubuntu/pool/universe/f/fmtlib/libfmt8_8.1.1+ds1-2_amd64.deb
curl -sfL -o "$T/dl/deps/libthrift-0.17.0_0.17.0-2+b2_amd64.deb" http://deb.debian.org/debian/pool/main/t/thrift/libthrift-0.17.0_0.17.0-2+b2_amd64.deb
for f in "$T/dl/deps"/*.deb; do dpkg-deb -x "$f" "$T/deps"; done
( cd "$T/dl" && sha256sum */*.deb ) > "$T/dl/SHA256SUMS"
echo "extracted; verify with: ( cd $T/dl && sha256sum -c SHA256SUMS ) against PROVENANCE.md"
