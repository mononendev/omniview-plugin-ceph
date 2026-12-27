#!/usr/bin/env python3
"""Minimal OSDMap file editor used to build test fixtures that osdmaptool cannot create itself
(erasure pools, pg_temp, primary_temp, primary affinity, upmaps, down/out OSDs, pool parameters).

It only rewrites the "client usable" section of the encoded map and re-computes the CRC.
It reads a map produced by `osdmaptool --createsimple` (any of reef/squid/tentacle) and writes
a new map.  It is test tooling, not part of the specification; its output is always re-read
by the official osdmaptool, which verifies the CRC and decodes every field.

Library use:  m = OSDMapFile.load(path); m.osd_state[3] = ...; m.save(path)
"""
import struct, sys, json

def _crc32c_table():
    t = []
    for i in range(256):
        c = i
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        t.append(c)
    return t
_T = _crc32c_table()
def crc32c(data, crc=0xFFFFFFFF):
    for b in data:
        crc = _T[(crc ^ b) & 0xFF] ^ (crc >> 8)
    return crc

OSD_EXISTS, OSD_UP = 1, 2

class R:
    def __init__(self, b, o=0): self.b, self.o = b, o
    def u8(self): v = self.b[self.o]; self.o += 1; return v
    def u32(self): v = struct.unpack_from("<I", self.b, self.o)[0]; self.o += 4; return v
    def i32(self): v = struct.unpack_from("<i", self.b, self.o)[0]; self.o += 4; return v
    def u64(self): v = struct.unpack_from("<Q", self.b, self.o)[0]; self.o += 8; return v
    def i64(self): v = struct.unpack_from("<q", self.b, self.o)[0]; self.o += 8; return v
    def raw(self, n): v = self.b[self.o:self.o + n]; self.o += n; return v
    def hdr(self):
        v = self.u8(); c = self.u8(); ln = self.u32(); return v, c, ln

def pg_enc(pool, seed): return struct.pack("<BQIi", 1, pool, seed, -1)
def pg_dec(r):
    assert r.u8() == 1
    pool = r.u64(); seed = r.u32(); r.i32(); return (pool, seed)

class Pool:
    """Wraps the encoded pg_pool_t body; only the fixed leading fields and flags/min_size are editable."""
    def __init__(self, hdr, body): self.v, self.compat, self.body = hdr[0], hdr[1], bytearray(body)
    def _g(self, fmt, off): return struct.unpack_from(fmt, self.body, off)[0]
    def _s(self, fmt, off, val): struct.pack_into(fmt, self.body, off, val)
    type = property(lambda s: s._g("<B", 0), lambda s, v: s._s("<B", 0, v))
    size = property(lambda s: s._g("<B", 1), lambda s, v: s._s("<B", 1, v))
    crush_rule = property(lambda s: s._g("<B", 2), lambda s, v: s._s("<B", 2, v))
    object_hash = property(lambda s: s._g("<B", 3), lambda s, v: s._s("<B", 3, v))
    pg_num = property(lambda s: s._g("<I", 4), lambda s, v: s._s("<I", 4, v))
    pgp_num = property(lambda s: s._g("<I", 8), lambda s, v: s._s("<I", 8, v))
    pg_num_target = property(lambda s: s._g("<I", 240), lambda s, v: s._s("<I", 240, v))
    pgp_num_target = property(lambda s: s._g("<I", 244), lambda s, v: s._s("<I", 244, v))
    pg_num_pending = property(lambda s: s._g("<I", 248), lambda s, v: s._s("<I", 248, v))
    flags = property(lambda s: s._g("<Q", 52), lambda s, v: s._s("<Q", 52, v))
    min_size = property(lambda s: s._g("<B", 64), lambda s, v: s._s("<B", 64, v))
    def set_pg_counts(self, pg_num, pgp_num=None):
        """Set pg_num/pgp_num and the target/pending counters consistently (a settled pool)."""
        pgp_num = pg_num if pgp_num is None else pgp_num
        self.pg_num = pg_num; self.pgp_num = pgp_num
        self.pg_num_target = pg_num; self.pgp_num_target = pgp_num; self.pg_num_pending = pg_num

class OSDMapFile:
    @classmethod
    def load(cls, path):
        m = cls(); m.raw = open(path, "rb").read(); m._parse(); return m

    def _parse(self):
        b = self.raw; r = R(b)
        self.wv, self.wc, wl = r.hdr()
        assert self.wv >= 8, "need struct_v >= 8 (crc present)"
        self.wrap_end = r.o + wl
        self.cv, self.cc, cl = r.hdr()
        cend = r.o + cl
        self.client_ver = self.cv
        self.head = r.raw(16 + 4 + 8 + 8)          # fsid, epoch, created, modified
        n = r.u32(); self.pools = {}
        for _ in range(n):
            pid = r.i64(); h = r.hdr(); self.pools[pid] = Pool(h, r.raw(h[2]))
        n = r.u32(); self.pool_name = {}
        for _ in range(n):
            pid = r.i64(); ln = r.u32(); self.pool_name[pid] = r.raw(ln)
        self.pool_max = r.i32()
        self.flags = r.u32()
        self.max_osd = r.i32()
        n = r.u32(); self.osd_state = [r.u32() for _ in range(n)]
        n = r.u32(); self.osd_weight = [r.u32() for _ in range(n)]
        n = r.u32(); self.client_addrs = []
        for _ in range(n):
            s = r.o; marker = r.u8(); assert marker == 2, "legacy addr encoding"
            assert r.u32() == 0, "non-empty address vectors are not supported"; self.client_addrs.append(b[s:r.o])
        n = r.u32(); self.pg_temp = {}
        for _ in range(n):
            k = pg_dec(r); c = r.u32(); self.pg_temp[k] = [r.i32() for _ in range(c)]
        n = r.u32(); self.primary_temp = {}
        for _ in range(n):
            k = pg_dec(r); self.primary_temp[k] = r.i32()
        n = r.u32(); self.primary_affinity = [r.u32() for _ in range(n)]
        ln = r.u32(); self.crush = r.raw(ln)
        s = r.o; n = r.u32()
        for _ in range(n):
            ln = r.u32(); r.raw(ln); m = r.u32()
            for _ in range(m):
                ln = r.u32(); r.raw(ln); ln = r.u32(); r.raw(ln)
        self.ecp = b[s:r.o]
        n = r.u32(); self.pg_upmap = {}
        for _ in range(n):
            k = pg_dec(r); c = r.u32(); self.pg_upmap[k] = [r.i32() for _ in range(c)]
        n = r.u32(); self.pg_upmap_items = {}
        for _ in range(n):
            k = pg_dec(r); c = r.u32(); self.pg_upmap_items[k] = [(r.i32(), r.i32()) for _ in range(c)]
        s = r.o
        # crush_version u32, new_removed_snaps, new_purged_snaps (both empty maps), last_up_change, last_in_change
        r.u32(); assert r.u32() == 0 and r.u32() == 0, "snap maps not empty"
        r.raw(16)
        self.mid = b[s:r.o]
        self.pg_upmap_primaries = {}
        if self.cv >= 10:
            n = r.u32()
            for _ in range(n):
                k = pg_dec(r); self.pg_upmap_primaries[k] = r.i32()
        assert r.o == cend, (r.o, cend)
        self.osd_section = b[cend:self.wrap_end - 4]   # osd-only section, kept verbatim

    def _enc_pgmap(self, d, enc):
        out = struct.pack("<I", len(d))
        for k in sorted(d): out += pg_enc(*k) + enc(d[k])
        return out

    def encode(self):
        o = bytearray(self.head)
        o += struct.pack("<I", len(self.pools))
        for pid in sorted(self.pools):
            p = self.pools[pid]; o += struct.pack("<q", pid) + struct.pack("<BBI", p.v, p.compat, len(p.body)) + bytes(p.body)
        o += struct.pack("<I", len(self.pool_name))
        for pid in sorted(self.pool_name): o += struct.pack("<qI", pid, len(self.pool_name[pid])) + self.pool_name[pid]
        o += struct.pack("<ii", self.pool_max, 0)[:4] if False else struct.pack("<i", self.pool_max)
        o += struct.pack("<I", self.flags) + struct.pack("<i", self.max_osd)
        o += struct.pack("<I", len(self.osd_state)) + b"".join(struct.pack("<I", v) for v in self.osd_state)
        o += struct.pack("<I", len(self.osd_weight)) + b"".join(struct.pack("<I", v) for v in self.osd_weight)
        o += struct.pack("<I", len(self.client_addrs)) + b"".join(self.client_addrs)
        o += self._enc_pgmap(self.pg_temp, lambda v: struct.pack("<I", len(v)) + b"".join(struct.pack("<i", x) for x in v))
        o += self._enc_pgmap(self.primary_temp, lambda v: struct.pack("<i", v))
        o += struct.pack("<I", len(self.primary_affinity)) + b"".join(struct.pack("<I", v) for v in self.primary_affinity)
        o += struct.pack("<I", len(self.crush)) + self.crush
        o += self.ecp
        o += self._enc_pgmap(self.pg_upmap, lambda v: struct.pack("<I", len(v)) + b"".join(struct.pack("<i", x) for x in v))
        o += self._enc_pgmap(self.pg_upmap_items, lambda v: struct.pack("<I", len(v)) + b"".join(struct.pack("<ii", a, b) for a, b in v))
        o += self.mid
        if self.cv >= 10:
            o += self._enc_pgmap(self.pg_upmap_primaries, lambda v: struct.pack("<i", v))
        client = struct.pack("<BBI", self.cv, self.cc, len(o)) + bytes(o)
        body = client + self.osd_section
        front = struct.pack("<BBI", self.wv, self.wc, len(body) + 4) + body
        crc = crc32c(front)
        # crc covers [start, crc_offset) and then the (empty) tail
        return front + struct.pack("<I", crc)

    def save(self, path): open(path, "wb").write(self.encode())

    # convenience -------------------------------------------------------------
    def set_osds(self, n, up=None, out=None):
        up = set(range(n)) if up is None else set(up); out = set(out or ())
        self.max_osd = n
        self.osd_state = [OSD_EXISTS | (OSD_UP if i in up else 0) for i in range(n)]
        self.osd_weight = [0 if i in out else 0x10000 for i in range(n)]
        self.client_addrs = [bytes([2, 0, 0, 0, 0])] * n

if __name__ == "__main__":
    m = OSDMapFile.load(sys.argv[1]); print(len(m.pools), m.max_osd, len(m.crush), "ok"); m.save(sys.argv[2])
