"""Locate and run the official Ceph binaries (extracted below /tmp/ceph/<release>, see fetch_ceph.sh)."""
import os, subprocess, re, json

ROOT = os.environ.get("CEPH_EXTRACT_ROOT", "/tmp/ceph")
RELEASES = ("reef", "squid", "tentacle")

def env_for(rel):
    r = f"{ROOT}/{rel}"
    e = dict(os.environ)
    e["LD_LIBRARY_PATH"] = f"{r}/usr/lib/x86_64-linux-gnu:{r}/usr/lib/ceph:{ROOT}/deps/usr/lib/x86_64-linux-gnu"
    return e

def tool(rel, name): return f"{ROOT}/{rel}/usr/bin/{name}"

def run(rel, name, *args, check=True, text=True):
    p = subprocess.run([tool(rel, name), *map(str, args)], capture_output=True, text=text, env=env_for(rel))
    if check and p.returncode != 0:
        raise RuntimeError(f"{name} {args}: rc={p.returncode}\n{p.stdout[-2000:]}\n{p.stderr[-2000:]}")
    return p.stdout, p.stderr

def version(rel):
    out, err = run(rel, "osdmaptool", "--version")     # crushtool has no --version; both tools come from the same package
    return [l for l in (out + err).splitlines() if l.startswith("ceph version")][0]

def crush_dump(rel, binfile):
    return json.loads(run(rel, "crushtool", "-i", binfile, "--dump", "-f", "json")[0])

def crush_test(rel, binfile, rule, nrep, x0, x1, weights=None, pool_id=None, extra=()):
    a = ["-i", binfile, "--test", "--show-mappings", "--rule", rule, "--num-rep", nrep, "--min-x", x0, "--max-x", x1]
    for d, v in (weights or {}).items(): a += ["--weight", d, v]
    if pool_id is not None: a += ["--pool-id", pool_id]
    out, err = run(rel, "crushtool", *a, *extra)
    res = {}
    for line in (out + err).splitlines():
        m = re.match(r"CRUSH rule (\d+) x (\d+) \[(.*)\]", line)
        if m: res[int(m.group(2))] = [int(v) for v in m.group(3).split(",")] if m.group(3) else []
    return res

PG_RE = re.compile(r"^(\d+)\.([0-9a-f]+) raw \(\[(.*?)\], p(-?\d+)\) up \(\[(.*?)\], p(-?\d+)\) acting \(\[(.*?)\], p(-?\d+)\)$")
def _ints(s): return [int(v) for v in s.split(",")] if s else []

def osdmap_pgs(rel, mapfile, pool):
    out, err = run(rel, "osdmaptool", "--test-map-pgs-dump-all", "--pool", pool, mapfile)
    res = {}
    for line in out.splitlines():
        m = PG_RE.match(line.strip())
        if m:
            res[int(m.group(2), 16)] = dict(raw=_ints(m.group(3)), raw_primary=int(m.group(4)), up=_ints(m.group(5)),
                                            up_primary=int(m.group(6)), acting=_ints(m.group(7)), acting_primary=int(m.group(8)))
    return res

def osdmap_dump(rel, mapfile):
    out, err = run(rel, "osdmaptool", "--dump", "json", mapfile)
    return json.loads(out[out.index("{"):])
