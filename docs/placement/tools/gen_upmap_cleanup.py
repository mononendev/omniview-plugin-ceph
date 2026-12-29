#!/usr/bin/env python3
"""Generate the upmap-cleanup vectors (spec section 18) with the official Ceph binaries.

Usage:
  gen_upmap_cleanup.py <outdir> [--workdir DIR] [--part clusters|hand|effects|all]

Needs the extracted official packages (tools/fetch_ceph.sh, default /tmp/ceph).  Nothing is installed.

What a case is
--------------
1. A synthetic cluster (crush map + pools + OSD states) is built from a seed; the official balancer
   (`osdmaptool --upmap`, tentacle) fills pg_upmap_items.  This is the "before" map.
2. One change is applied (mark out / mark in / crush map replacement / pool rule / pool size /
   crush weight / bucket move).  Crush edits are made by the official `crushtool`
   (--reweight-item, --move) or by compiling a re-rendered text map; OSD weights and pool fields by
   osdmap_edit.py.  The result is the "after_change" map: the map the monitor holds in memory after it
   has applied its pending incremental and *before* it cleans upmaps.
3. The cleanup is run by the official code: `osdmaptool --upmap-cleanup <file> <map>` runs the very
   function the monitor calls on that in-memory map; the printed commands are parsed and applied
   to the map.  The result is "after_cleanup".
4. For all three states the resulting raw/up/acting of every PG is computed by
   `osdmaptool --test-map-pgs-dump-all` (tentacle; squid and reef are compared, differences recorded).

The generator is deterministic: no randomness other than the LCG below; the balancer is deterministic
for a fixed map (its seed is the default).
"""
import sys, os, json, re, hashlib, copy, shutil, argparse, subprocess

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cephbin as C
from osdmap_edit import OSDMapFile, OSD_EXISTS, OSD_UP

REL = ("reef", "squid", "tentacle")
NONE = 0x7fffffff
FLAG_HASHPSPOOL = 1
REP, EC = 1, 3


def w16(x):
    return int(round(x * 65536))


class LCG:
    def __init__(self, s):
        self.s = s & (2**64 - 1)

    def next(self, n):
        self.s = (self.s * 6364136223846793005 + 1442695040888963407) & (2**64 - 1)
        return (self.s >> 33) % n


# ---------------------------------------------------------------------------------------------
# Topology model -> text crush map
# ---------------------------------------------------------------------------------------------
class Topo:
    """root -> racks -> hosts -> osds, explicit bucket ids, optional device classes."""

    def __init__(self):
        self.racks = []      # [{name,id,hosts:[{name,id,osds:[[osd,weight16]]}]}]
        self.classes = {}    # osd -> class
        self.max_osd = 0
        self.extra_rules = []   # raw rule text blocks
        self.tunables = "jewel"

    def clone(self):
        return copy.deepcopy(self)

    def hosts(self):
        return [h for r in self.racks for h in r["hosts"]]

    def render(self):
        t = ["tunable choose_local_tries 0", "tunable choose_local_fallback_tries 0", "tunable choose_total_tries 50",
             "tunable chooseleaf_descend_once 1", "tunable chooseleaf_vary_r 1", "tunable chooseleaf_stable 1",
             "tunable straw_calc_version 1", "tunable allowed_bucket_algs 54"]
        for o in range(self.max_osd):
            c = self.classes.get(o)
            t.append(f"device {o} osd.{o}" + (f" class {c}" if c else ""))
        t += ["type 0 osd", "type 1 host", "type 3 rack", "type 11 root"]

        def wt(items):
            return sum(w for _, w in items)

        for r in self.racks:
            for h in r["hosts"]:
                t.append(f"host {h['name']} {{\n\tid {h['id']}\n\talg straw2\n\thash 0")
                for o, w in h["osds"]:
                    t.append(f"\titem osd.{o} weight {w / 65536:.5f}")
                t.append("}")
        for r in self.racks:
            t.append(f"rack {r['name']} {{\n\tid {r['id']}\n\talg straw2\n\thash 0")
            for h in r["hosts"]:
                t.append(f"\titem {h['name']} weight {sum(w for _, w in h['osds']) / 65536:.5f}")
            t.append("}")
        t.append("root default {\n\tid -1\n\talg straw2\n\thash 0")
        for r in self.racks:
            t.append(f"\titem {r['name']} weight {sum(w for h in r['hosts'] for _, w in h['osds']) / 65536:.5f}")
        t.append("}")
        t.append(rule_text(0, "rep_host", "replicated", ["take default", "chooseleaf firstn 0 type host", "emit"]))
        t.append(rule_text(1, "rep_rack", "replicated", ["take default", "chooseleaf firstn 0 type rack", "emit"]))
        t.append(rule_text(2, "ec_host", "erasure", ["set_chooseleaf_tries 5", "set_choose_tries 100", "take default", "chooseleaf indep 0 type host", "emit"]))
        if self.classes:
            t.append(rule_text(3, "rep_ssd", "replicated", ["take default class ssd", "chooseleaf firstn 0 type host", "emit"]))
            t.append(rule_text(4, "rep_hdd", "replicated", ["take default class hdd", "chooseleaf firstn 0 type host", "emit"]))
        t += self.extra_rules
        return "\n".join(t) + "\n"


def rule_text(rid, name, typ, steps):
    s = "\n".join(f"\tstep {x}" for x in steps)
    return f"rule {name} {{\n\tid {rid}\n\ttype {typ}\n{s}\n}}"


def make_topo(seed, classes=False):
    rng = LCG(seed * 7919 + 13)
    t = Topo()
    nracks = 3 + rng.next(2)
    hpr = 2 + rng.next(2)
    wch = [1.0, 1.0, 2.0, 0.5, 4.0, 3.0, 1.0, 2.0]
    osd = 0
    bid = -2
    for r in range(nracks):
        hosts = []
        for h in range(hpr):
            n = 2 + rng.next(2)
            osds = []
            for _ in range(n):
                osds.append([osd, w16(wch[rng.next(len(wch))])])
                if classes:
                    t.classes[osd] = "ssd" if (osd % 3 == 0) else "hdd"
                osd += 1
            hosts.append({"name": f"host{r}{h}", "id": bid, "osds": osds})
            bid -= 1
        t.racks.append({"name": f"rack{r}", "id": 0, "hosts": hosts})
    for r in t.racks:
        r["id"] = bid
        bid -= 1
    t.max_osd = osd
    return t


# ---------------------------------------------------------------------------------------------
# helpers around the official tools
# ---------------------------------------------------------------------------------------------
class Env:
    def __init__(self, work):
        self.work = work
        os.makedirs(work, exist_ok=True)
        self.n = 0

    def path(self, name):
        return os.path.join(self.work, name)


def compile_crush(rel, env, text, tag):
    txt = env.path(f"{tag}.txt")
    out = env.path(f"{tag}.{rel}.bin")
    open(txt, "w").write(text)
    C.run(rel, "crushtool", "-c", txt, "-o", out)
    return out


def crushtool_edit(rel, env, src_bin, tag, *args):
    out = env.path(f"{tag}.{rel}.bin")
    C.run(rel, "crushtool", "-i", src_bin, *args, "-o", out)
    return out


def pool_dict(pid, name, typ, size, rule, pg_num, pgp_num=None, flags=FLAG_HASHPSPOOL):
    return dict(id=pid, name=name, type=typ, size=size, min_size=(max(1, size - 1) if typ == EC else max(1, size - size // 2)),
                rule=rule, pg_num=pg_num, pgp_num=pgp_num or pg_num, flags=flags)


def build_osdmap(rel, env, tag, crush_bin, nosd, pools, *, out=(), down=(), nonexist=(), reweight=None,
                 pg_upmap=None, pg_upmap_items=None, pg_upmap_primaries=None, pg_temp=None, primary_temp=None):
    path = env.path(f"{tag}.{rel}.osdmap")
    C.run(rel, "osdmaptool", "--createsimple", nosd, "--with-default-pool", "--clobber", path)
    m = OSDMapFile.load(path)
    m.crush = open(crush_bin, "rb").read()
    m.max_osd = nosd
    m.osd_state = [0 if i in nonexist else OSD_EXISTS | (0 if i in down else OSD_UP) for i in range(nosd)]
    m.osd_weight = [0 if i in out else 0x10000 for i in range(nosd)]
    for o, w in (reweight or {}).items():
        m.osd_weight[o] = w
    base = m.pools[1]
    m.pools, m.pool_name = {}, {}
    for p in pools:
        q = copy.deepcopy(base)
        q.type, q.size, q.min_size, q.crush_rule, q.flags, q.object_hash = p["type"], p["size"], p["min_size"], p["rule"], p["flags"], 2
        q.set_pg_counts(p["pg_num"], p["pgp_num"])
        m.pools[p["id"]] = q
        m.pool_name[p["id"]] = p["name"].encode()
    m.pool_max = max(m.pools)
    m.pg_temp = dict(pg_temp or {})
    m.primary_temp = dict(primary_temp or {})
    m.pg_upmap = {k: list(v) for k, v in (pg_upmap or {}).items()}
    m.pg_upmap_items = {k: list(v) for k, v in (pg_upmap_items or {}).items()}
    m.pg_upmap_primaries = dict(pg_upmap_primaries or {})
    m.save(path)
    return path


def pg_str(k):
    return f"{k[0]}.{k[1]:x}"


def parse_pg(s):
    a, b = s.split(".")
    return (int(a), int(b, 16))


def apply_commands(path, text):
    """Apply the `ceph osd ...` upmap commands printed by osdmaptool to the map file."""
    m = OSDMapFile.load(path)
    applied = []
    for line in text.splitlines():
        line = line.strip()
        if not line.startswith("ceph osd "):
            continue
        a = line.split()[2:]
        cmd = a[0]
        applied.append(" ".join(line.split()[1:]))
        if cmd == "rm-pg-upmap":
            m.pg_upmap.pop(parse_pg(a[1]), None)
        elif cmd == "pg-upmap":
            m.pg_upmap[parse_pg(a[1])] = [int(x) for x in a[2:]]
        elif cmd == "rm-pg-upmap-items":
            m.pg_upmap_items.pop(parse_pg(a[1]), None)
        elif cmd == "pg-upmap-items":
            v = [int(x) for x in a[2:]]
            m.pg_upmap_items[parse_pg(a[1])] = list(zip(v[0::2], v[1::2]))
        elif cmd == "rm-pg-upmap-primary":
            m.pg_upmap_primaries.pop(parse_pg(a[1]), None)
        elif cmd == "pg-upmap-primary":
            m.pg_upmap_primaries[parse_pg(a[1])] = int(a[2])
        else:
            raise RuntimeError("unknown command " + line)
    return m, applied


def run_cleanup(rel, env, tag, path):
    sh = env.path(f"{tag}.{rel}.cleanup.sh")
    if os.path.exists(sh):
        os.remove(sh)
    C.run(rel, "osdmaptool", "--upmap-cleanup", sh, path)
    text = open(sh).read() if os.path.exists(sh) else ""
    out = env.path(f"{tag}.{rel}.cleaned.osdmap")
    shutil.copy(path, out)
    m, applied = apply_commands(out, text)
    m.save(out)
    return out, applied


def run_balancer(env, tag, path, pool_names, max_changes=40, deviation=1):
    for pn in pool_names:
        sh = env.path(f"{tag}.bal.{pn}.sh")
        C.run("tentacle", "osdmaptool", "--upmap", sh, "--upmap-max", max_changes, "--upmap-deviation", deviation,
              "--upmap-pool", pn, "--save", path)
    return OSDMapFile.load(path)


def balanced_tables(env, tag, crush_bin, nosd, pools, primaries=False, **kw):
    """Run the official balancer (items) and optionally the official read balancer (primaries)."""
    path = build_osdmap("tentacle", env, tag + ".bal", crush_bin, nosd, pools, **kw)
    m = run_balancer(env, tag, path, [p["name"] for p in pools])
    tables = dict(pg_upmap=dict(m.pg_upmap), pg_upmap_items=dict(m.pg_upmap_items), pg_upmap_primaries=dict(m.pg_upmap_primaries))
    if primaries:
        sh = env.path(f"{tag}.read.sh")
        C.run("tentacle", "osdmaptool", "--read", sh, "--read-pool", "rep_host", path)   # prints commands, does not modify the file
        mm, _ = apply_commands(path, open(sh).read())
        tables["pg_upmap_primaries"] = dict(mm.pg_upmap_primaries)
    return tables


# ---------------------------------------------------------------------------------------------
# state capture
# ---------------------------------------------------------------------------------------------
POOL_KEYS = ["pool", "pool_name", "type", "size", "min_size", "crush_rule", "object_hash", "pg_num", "pg_placement_num",
             "pg_num_target", "pg_placement_num_target", "pg_num_pending", "flags", "erasure_code_profile", "is_stretch_pool"]
OSD_KEYS = ["osd", "up", "in", "weight", "primary_affinity", "state"]
NODE_KEYS = ["id", "name", "type", "type_id", "children", "device_class", "crush_weight", "exists", "status", "reweight",
             "primary_affinity"]


def trim_dump(d):
    keep = {k: d[k] for k in ("epoch", "fsid", "max_osd", "require_osd_release", "pg_upmap", "pg_upmap_items",
                               "pg_upmap_primaries", "pg_temp", "primary_temp") if k in d}
    keep["pools"] = [{k: p[k] for k in POOL_KEYS if k in p} for p in d["pools"]]
    keep["osds"] = [{k: o[k] for k in OSD_KEYS if k in o} for o in d["osds"]]
    return keep


def trim_tree(t):
    f = lambda n: {k: n[k] for k in NODE_KEYS if k in n}
    return {"nodes": [f(n) for n in t["nodes"]], "stray": [f(n) for n in t["stray"]]}


def canonical_line(pool, ps, r):
    return f"{pool}.{ps:x} " + json.dumps([r["raw"], r["raw_primary"], r["up"], r["up_primary"], r["acting"], r["acting_primary"]], separators=(",", ":"))


def state_doc(rel, env, tag, path, interesting):
    """osd dump, tree, per-pool pg results (hash of all, explicit rows for interesting PGs)."""
    d = C.osdmap_dump(rel, path)
    out, _ = C.run(rel, "osdmaptool", "--tree=json", path)
    tree = json.loads(out[out.index("{"):])
    pools = {}
    full = {}
    for p in d["pools"]:
        res = C.osdmap_pgs(rel, path, p["pool"])
        full[p["pool"]] = res
        text = "\n".join(canonical_line(p["pool"], ps, res[ps]) for ps in sorted(res))
        pools[str(p["pool"])] = dict(pg_num=p["pg_num"], sha256=hashlib.sha256(text.encode()).hexdigest())
    return d, tree, pools, full


def rows(full, keys):
    out = {}
    for (pool, ps) in sorted(keys):
        r = full.get(pool, {}).get(ps)
        if r is not None:
            out[pg_str((pool, ps))] = [r["raw"], r["raw_primary"], r["up"], r["up_primary"], r["acting"], r["acting_primary"]]
    return out


def differing(a, b):
    out = set()
    for pool, res in b.items():
        for ps, r in res.items():
            if a.get(pool, {}).get(ps) != r:
                out.add((pool, ps))
    return out


def table_keys(d):
    ks = set()
    for k in ("pg_upmap", "pg_upmap_items", "pg_upmap_primaries"):
        for e in d.get(k, []):
            ks.add(parse_pg(e["pgid"]))
    return ks


def tables_equal(a, b):
    return all(a[k] == b[k] for k in ("pg_upmap", "pg_upmap_items", "pg_upmap_primaries"))


def run_scenario(env, case_id, kind, desc, crush_bin_by_rel, nosd, pools_before, before_kw, change, check_all=True):
    """change(rel, env, m: OSDMapFile, crush_bin) -> (m, crush_bin_after); returns the case document.

    before_kw carries osd states and the upmap tables; all three releases get identical inputs."""
    docs = {}
    for rel in REL:
        tag = f"{case_id}"
        before = build_osdmap(rel, env, tag + ".before", crush_bin_by_rel[rel], nosd, pools_before, **before_kw)
        m = OSDMapFile.load(before)
        m, cb_after = change(rel, env, m, crush_bin_by_rel[rel], tag)
        after_change = env.path(f"{tag}.{rel}.after_change.osdmap")
        m.save(after_change)
        cleaned, cmds = run_cleanup(rel, env, tag, after_change)
        # second pass: cleaning a cleaned map must be a no-op
        _, again = run_cleanup(rel, env, tag + ".again", cleaned)
        docs[rel] = dict(before=before, after_change=after_change, cleaned=cleaned, cmds=cmds, again=again, crush_after=cb_after)
    t = docs["tentacle"]
    interesting = set()
    st = {}
    for name in ("before", "after_change", "cleaned"):
        st[name] = state_doc("tentacle", env, case_id, t[name], None)
        interesting |= table_keys(st[name][0])
    # cross-release agreement on the mapping of every state
    diffs = {}
    for rel in ("squid", "reef"):
        for name in ("before", "after_change", "cleaned"):
            d_, tree_, pools_, full_ = state_doc(rel, env, case_id, docs[rel][name], None)
            if name != "cleaned":
                assert pools_ == st[name][2], (case_id, rel, name, "mapping differs between releases")
            elif pools_ != st[name][2]:
                diffs.setdefault(rel, []).append("cleaned map differs")
    for rel in ("squid", "reef"):
        if docs[rel]["cmds"] != t["cmds"]:
            diffs.setdefault(rel + "_commands", docs[rel]["cmds"])
    assert docs["squid"]["cmds"] == t["cmds"], (case_id, "squid and tentacle disagree", docs["squid"]["cmds"], t["cmds"])
    # PGs whose result differs between states are interesting too
    for a, b in (("before", "after_change"), ("after_change", "cleaned")):
        for pool, res in st[a][3].items():
            for ps, r in res.items():
                if st[b][3][pool].get(ps) != r:
                    interesting.add((pool, ps))
    KEYS = table_keys(st["before"][0]) | table_keys(st["after_change"][0])
    crush_before = C.crush_dump("tentacle", crush_export(env, case_id + ".b", t["before"]))
    crush_after = C.crush_dump("tentacle", crush_export(env, case_id + ".a", t["after_change"]))
    doc = dict(
        id=case_id, kind=kind, description=desc,
        upmap_entries_before=sum(len(st["before"][0][k]) for k in ("pg_upmap", "pg_upmap_items", "pg_upmap_primaries")),
        cleanup_commands=t["cmds"], second_cleanup_pass_commands=t["again"],
        reef_differs=diffs or None,
        states=dict(
            before=dict(osd_dump=trim_dump(st["before"][0]), osd_tree=trim_tree(st["before"][1]), pools=st["before"][2],
                        rows_of_pgs_with_upmap_entries=rows(st["before"][3], KEYS)),
            after_change=dict(osd_dump=trim_dump(st["after_change"][0]),
                              osd_tree=(trim_tree(st["after_change"][1]) if trim_tree(st["after_change"][1]) != trim_tree(st["before"][1]) else "same_as_before"),
                              pools=st["after_change"][2],
                              rows_that_differ_from_before=rows(st["after_change"][3], differing(st["before"][3], st["after_change"][3]) & KEYS)),
            after_cleanup=dict(osd_dump="same_as_after_change_except_upmap_tables",
                               pg_upmap=st["cleaned"][0]["pg_upmap"], pg_upmap_items=st["cleaned"][0]["pg_upmap_items"],
                               pg_upmap_primaries=st["cleaned"][0]["pg_upmap_primaries"],
                               osd_tree="same_as_after_change", pools=st["cleaned"][2],
                               rows_that_differ_from_after_change=rows(st["cleaned"][3], differing(st["after_change"][3], st["cleaned"][3]) & KEYS))),
        crush_dump_before=crush_before,
        crush_dump_after_change=(crush_after if crush_after != crush_before else "same_as_before"),
    )
    return doc


def crush_export(env, tag, osdmap):
    out = env.path(f"{tag}.crush")
    C.run("tentacle", "osdmaptool", "--export-crush", out, osdmap)
    return out


# ---------------------------------------------------------------------------------------------
# changes
# ---------------------------------------------------------------------------------------------
def osds_in_items(tables):
    to, frm = {}, {}
    for pairs in tables["pg_upmap_items"].values():
        for a, b in pairs:
            frm[a] = frm.get(a, 0) + 1
            to[b] = to.get(b, 0) + 1
    return to, frm


def top(d, n=1, skip=()):
    return [k for k, _ in sorted(d.items(), key=lambda kv: (-kv[1], kv[0])) if k not in skip][:n]


def ch_out(osds):
    def f(rel, env, m, cb, tag):
        for o in osds:
            m.osd_weight[o] = 0
        return m, cb
    return f


def ch_in(osds, weight):
    def f(rel, env, m, cb, tag):
        for o in osds:
            m.osd_weight[o] = weight
        return m, cb
    return f


def ch_pool_rule(pool, rule):
    def f(rel, env, m, cb, tag):
        m.pools[pool].crush_rule = rule
        return m, cb
    return f


def ch_pool_size(pool, size):
    def f(rel, env, m, cb, tag):
        m.pools[pool].size = size
        m.pools[pool].min_size = max(1, size - size // 2) if m.pools[pool].type == REP else m.pools[pool].min_size
        return m, cb
    return f


def ch_crush_text(text):
    def f(rel, env, m, cb, tag):
        nb = compile_crush(rel, env, text, tag + ".replaced")
        m.crush = open(nb, "rb").read()
        return m, nb
    return f


def ch_crushtool(*args):
    def f(rel, env, m, cb, tag):
        nb = crushtool_edit(rel, env, cb, tag + ".edited", *args)
        m.crush = open(nb, "rb").read()
        return m, nb
    return f


# ---------------------------------------------------------------------------------------------
# the 42+ cluster cases
# ---------------------------------------------------------------------------------------------
def cluster_pools(topo):
    pools = [pool_dict(1, "rep_host", REP, 3, 0, 128), pool_dict(2, "ec_host", EC, 4, 2, 64), pool_dict(3, "rep_rack", REP, 2, 1, 64)]
    if topo.classes:
        pools.append(pool_dict(4, "rep_ssd", REP, 2, 3, 64))
    return pools


KINDS = ["out", "in", "crush_replace", "pool_rule", "pool_size", "crush_weight", "bucket_move"]


def build_cluster_case(env, seed, kind, variant):
    topo = make_topo(seed, classes=(seed % 3 == 0))
    pools = cluster_pools(topo)
    nosd = topo.max_osd
    text = topo.render()
    cb = {r: compile_crush(r, env, text, f"c{seed}") for r in REL}
    kw = {}
    if kind == "in":
        victim = [seed % nosd, (seed * 5 + 3) % nosd][:1 + (variant % 2)]
        kw = dict(out=tuple(victim))
    tables = balanced_tables(env, f"c{seed}.{kind}{variant}", cb["tentacle"], nosd, pools, primaries=(variant % 3 == 0), **kw)
    tables_kw = dict(kw, **tables)
    to, frm = osds_in_items(tables)
    used = sorted(set(to) | set(frm))
    cid = f"{kind}_{seed:02d}_{variant}"
    desc = ""
    if kind == "out":
        pick = top(to, 1 + variant % 2)
        change = ch_out(pick)
        desc = f"osd.{','.join(map(str, pick))} (most frequent upmap target) marked out (weight 0)"
    elif kind == "in":
        w = 0x10000 if variant % 2 == 0 else 0x8000
        change = ch_in(kw["out"], w)
        desc = f"osd {list(kw['out'])} (out when the balancer ran) marked in; weight restored to {w / 65536} (old_weight restore or fresh in)"
    elif kind == "crush_replace":
        t2 = topo.clone()
        v = variant % 3
        if v == 0:   # remove one upmap-referenced OSD from its host (device stays in the map, leaves the tree)
            o = top(to, 1)[0]
            for h in t2.hosts():
                h["osds"] = [x for x in h["osds"] if x[0] != o]
            desc = f"replacement map without osd.{o} in any bucket"
        elif v == 1:  # zero crush weight on a whole host
            h = t2.hosts()[seed % len(t2.hosts())]
            for x in h["osds"]:
                x[1] = 0
            desc = f"replacement map: all OSDs of {h['name']} have crush weight 0"
        else:        # move a host to another rack
            a, b = t2.racks[0], t2.racks[-1]
            h = a["hosts"].pop()
            b["hosts"].insert(0, h)
            desc = f"replacement map: {h['name']} moved from {a['name']} to {b['name']}"
        change = ch_crush_text(t2.render())
    elif kind == "pool_rule":
        if topo.classes:
            change = ch_pool_rule(1, 3)
            desc = "pool 1 (rep_host) switched to rule 3 (class ssd root)"
        elif variant % 2 == 0:
            change = ch_pool_rule(1, 1)
            desc = "pool 1 (replicated) rule host -> rack"
        else:
            change = ch_pool_rule(3, 0)
            desc = "pool 3 (replicated size 2) rule rack -> host"
    elif kind == "pool_size":
        if variant % 2 == 0:
            change = ch_pool_size(1, 2); desc = "pool 1 size 3 -> 2"
        else:
            change = ch_pool_size(1, 4); desc = "pool 1 size 3 -> 4"
    elif kind == "crush_weight":
        o = top(to, 1)[0] if to else 0
        w = [0, 0, 0.25][variant % 3] if True else 0
        cbf = ch_crushtool("--reweight-item", f"osd.{o}", str(w))
        change = cbf
        desc = f"crush weight of osd.{o} set to {w} (crushtool --reweight-item)"
    elif kind == "bucket_move":
        hosts = topo.hosts()
        h = hosts[(seed + variant) % len(hosts)]
        cur = [r["name"] for r in topo.racks if h in r["hosts"]][0]
        other = [r["name"] for r in topo.racks if r["name"] != cur][variant % (len(topo.racks) - 1)]
        change = ch_crushtool("--move", h["name"], "--loc", "rack", other)
        desc = f"{h['name']} moved from {cur} to {other} (crushtool --move)"
    return run_scenario(env, cid, kind, desc, cb, nosd, pools, tables_kw, change)


# ---------------------------------------------------------------------------------------------
# hand cases: one per check.  12 OSDs: 3 racks x 2 hosts x 2 OSDs, all weight 1.
# ---------------------------------------------------------------------------------------------
def hand_topo(classes=False):
    t = Topo()
    osd, bid = 0, -2
    for r in range(3):
        hosts = []
        for h in range(2):
            hosts.append({"name": f"host{r}{h}", "id": bid, "osds": [[osd, 65536], [osd + 1, 65536]]})
            if classes:
                t.classes[osd] = "ssd"; t.classes[osd + 1] = "hdd"
            osd += 2; bid -= 1
        t.racks.append({"name": f"rack{r}", "id": 0, "hosts": hosts})
    for r in t.racks:
        r["id"] = bid; bid -= 1
    t.max_osd = osd
    return t


def hand_pools():
    return [pool_dict(1, "rep3", REP, 3, 0, 32), pool_dict(2, "ec4", EC, 4, 2, 16), pool_dict(3, "rep2rack", REP, 2, 1, 16)]


def raw_of(rel, env, crush_bin, pools, pool, ps, **kw):
    p = build_osdmap(rel, env, f"probe{pool}", crush_bin, 12, pools, **kw)
    return C.osdmap_pgs(rel, p, pool)[ps]["raw"]


def hand_cases(env):
    out = []
    t = hand_topo()
    text = t.render()
    cb = {r: compile_crush(r, env, text, "hand") for r in REL}
    pools = hand_pools()
    raw = {(p["id"], ps): C.osdmap_pgs("tentacle", build_osdmap("tentacle", env, "hand.probe", cb["tentacle"], 12, pools), p["id"])[ps]["raw"]
           for p in pools for ps in range(p["pg_num"])}
    host_of = {o: o // 2 for o in range(12)}
    rack_of = {o: o // 4 for o in range(12)}

    def free_other_rack(pg):
        return [o for o in range(12) if rack_of[o] not in {rack_of[x] for x in raw[pg] if x != NONE}][0]

    def free_same_host_neighbor(pg, x):
        return x ^ 1

    def fresh(pg, avoid_hosts=True):
        r = raw[pg]
        c = [o for o in range(12) if o not in r and (not avoid_hosts or host_of[o] not in {host_of[x] for x in r})]
        return c

    def case(cid, desc, tables, change, pools_=None, crush_bins=None, **kw):
        nonlocal out
        out.append(run_scenario(env, "hand_" + cid, "hand", desc, crush_bins or cb, 12, pools_ or pools, dict(kw, **tables), change))

    nochange = ch_out(())
    E = dict(pg_upmap={}, pg_upmap_items={}, pg_upmap_primaries={})
    p = (1, 0)
    r0 = raw[p]
    # 01 valid entry is kept (several PGs, different shapes)
    items_ok = {(1, 1): [(raw[(1, 1)][0], fresh((1, 1))[0])], (1, 2): [(raw[(1, 2)][1], fresh((1, 2))[0])],
                (2, 1): [(raw[(2, 1)][2], fresh((2, 1))[0])], (3, 1): [(raw[(3, 1)][0], free_other_rack((3, 1)))]}
    case("01_valid_kept", "valid items on replicated, EC and rack-rule pools; nothing changes -> nothing removed",
         dict(E, pg_upmap_items=items_ok), nochange)
    # 02 pool does not exist (table only) - the entry is removed
    case("02_pool_gone", "entries for a pool that is not in the map are removed (pg is gone)",
         dict(E, pg_upmap_items={(9, 0): [(0, 1)], (1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])]},
              pg_upmap={(9, 1): [0, 2, 4]}), nochange)
    # 03 target out, one pair of two (partial) and sole pair (whole)
    a = raw[(1, 4)]; b = fresh((1, 4))
    c = raw[(1, 5)]; d = fresh((1, 5))
    tb = dict(E, pg_upmap_items={(1, 4): [(a[0], b[0]), (a[1], b[1])], (1, 5): [(c[0], d[0])]})
    case("03_target_out", "one target of two pairs marked out -> that pair dropped, entry rewritten; sole pair out -> entry removed",
         tb, ch_out((b[0], d[0])))
    # 04 source not in raw: pair is a no-op
    c1 = raw[(1, 6)]; f1 = fresh((1, 6))
    nonmember = [o for o in range(12) if o not in c1][0]
    case("04_noop_pairs", "pair whose source is not in the raw set dropped (partial); entry with only no-op pairs removed",
         dict(E, pg_upmap_items={(1, 6): [(nonmember, f1[0]), (c1[0], f1[1] if len(f1) > 1 else f1[0])],
                                 (1, 7): [(o, fresh((1, 7))[0]) for o in [x for x in range(12) if x not in raw[(1, 7)]][:1]]}),
         nochange)
    # 05 pg_upmap checks
    def distinct_host_list(pg):
        for a in range(6):
            for b in range(a + 1, 6):
                for c in range(b + 1, 6):
                    cand = [a * 2, b * 2 + 1, c * 2]
                    if cand != raw[pg] and len({rack_of[x] for x in cand}) >= 1:
                        return cand
    case("05_pg_upmap", "pg_upmap: equal to raw (redundant) removed; wrong length removed; valid different list (distinct hosts, right size) kept",
         dict(E, pg_upmap={(1, 8): list(raw[(1, 8)]), (1, 9): [raw[(1, 9)][0], raw[(1, 9)][1]],
                           (1, 10): distinct_host_list((1, 10))}),
         nochange)
    # 06 failure-domain duplicate created by items
    g = raw[(1, 11)]
    same_host_partner = g[0] ^ 1 if (g[0] ^ 1) not in g else None
    tab = dict(E, pg_upmap_items={(1, 11): [(g[1], same_host_partner)]} if same_host_partner is not None else {})
    tab["pg_upmap_primaries"] = {}
    case("06_domain_dup_host", "items put two replicas in one host (chooseleaf host rule) -> whole entry removed",
         tab, nochange)
    gr = raw[(3, 2)]
    partner_rack = [o for o in range(12) if rack_of[o] == rack_of[gr[0]] and o != gr[0]][0]
    case("07_domain_dup_rack", "items put both replicas of a size-2 rack rule in one rack -> removed",
         dict(E, pg_upmap_items={(3, 2): [(gr[1], partner_rack)]}), nochange)
    # 08 pool rule: choose firstn rack + chooseleaf host (two-step) : count check
    # 09 target crush weight 0 / not in tree after change
    q = raw[(1, 12)]; fr = fresh((1, 12))[0]
    case("09_target_crush_weight0", "target OSD gets crush weight 0 (crushtool --reweight-item) -> entry removed (adjusted weight 0)",
         dict(E, pg_upmap_items={(1, 12): [(q[0], fr)]}), ch_crushtool("--reweight-item", f"osd.{fr}", "0"))
    case("10_source_crush_weight0_irrelevant", "crush weight 0 on an OSD that is neither target nor in the up set: entry kept",
         dict(E, pg_upmap_items={(1, 13): [(raw[(1, 13)][0], fresh((1, 13))[0])]}),
         ch_crushtool("--reweight-item", f"osd.{[o for o in range(12) if o not in raw[(1,13)] and o != fresh((1,13))[0]][0]}", "0"))
    # 11 OSD removed from the tree
    t2 = t.clone(); tgt = fresh((1, 14))[0]
    for h in t2.hosts():
        h["osds"] = [x for x in h["osds"] if x[0] != tgt]
    case("11_osd_leaves_tree", "target OSD removed from all buckets by a replacement crush map -> entry removed",
         dict(E, pg_upmap_items={(1, 14): [(raw[(1, 14)][0], tgt)]}), ch_crush_text(t2.render()))
    # 12 down target kept; reweight partial kept
    tg = fresh((1, 15))[0]
    case("12_down_and_partial", "target OSD down: entry kept (down is not checked); other entry with partially-out (0.5) target kept",
         dict(E, pg_upmap_items={(1, 15): [(raw[(1, 15)][0], tg)], (1, 16): [(raw[(1, 16)][0], fresh((1, 16))[0])]}),
         nochange, down=(tg,), reweight={fresh((1, 16))[0]: 0x8000})
    # 13 pg_upmap with target out -> entry removed entirely incl. items and primary
    case("13_pg_upmap_target_out", "pg_upmap entry containing an OSD that is out -> removed",
         dict(E, pg_upmap={(1, 17): [fresh((1, 17))[0], raw[(1, 17)][1], raw[(1, 17)][2]]}), ch_out((fresh((1, 17))[0],)))
    # 14 primaries
    pr = raw[(1, 18)]
    pr2 = raw[(1, 19)]
    ex = [o for o in range(12) if o not in raw[(1, 20)] and host_of[o] not in {host_of[x] for x in raw[(1, 20)]}][0]
    case("14_primary", "pg_upmap_primaries: valid (member at index>0) kept; already primary removed; not a member removed; member introduced by an items pair removed",
         dict(E, pg_upmap_primaries={(1, 18): pr[1], (1, 19): pr2[0], (1, 21): 11 if 11 not in raw[(1, 21)] else 10, (1, 20): ex},
              pg_upmap_items={(1, 20): [(raw[(1, 20)][2], ex)]}), nochange)
    # 15 primary entry dropped together with its pg's other entries by domain duplicate
    g = raw[(1, 22)]; pt = g[0] ^ 1 if (g[0] ^ 1) not in g else None
    case("15_primary_follows_entry", "an items entry removed for a domain duplicate takes the pg_upmap_primaries entry of the same pg with it",
         dict(E, pg_upmap_items={(1, 22): [(g[1], pt)]} if pt is not None else {}, pg_upmap_primaries={(1, 22): g[2]}), nochange)
    # 16 pg_num shrink: ps >= pg_num_pending removed; primaries of the pool all removed
    def shrink(rel, env, m, cbin, tag):
        m.pools[1].set_pg_counts(24, 24)
        return m, cbin
    case("16_pg_num_shrunk", "pool 1 pg_num 32 -> 24: entries for ps >= 24 removed; (squid+) ALL pg_upmap_primaries of the pool removed",
         dict(E, pg_upmap_items={(1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])], (1, 28): [(raw[(1, 28)][0], fresh((1, 28))[0])]},
              pg_upmap_primaries={(1, 5): raw[(1, 5)][1], (1, 29): raw[(1, 29)][1]}), shrink)
    # 17 pg_num grows: nothing removed
    def grow(rel, env, m, cbin, tag):
        m.pools[1].set_pg_counts(64, 64)
        return m, cbin
    case("17_pg_num_grown", "pool 1 pg_num 32 -> 64: nothing removed",
         dict(E, pg_upmap_items={(1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])]}, pg_upmap_primaries={(1, 5): raw[(1, 5)][1]}), grow)
    # 18 pending merge: pg_num_pending < pg_num
    def pending(rel, env, m, cbin, tag):
        m.pools[1].pg_num_pending = 24; m.pools[1].pg_num_target = 24
        return m, cbin
    case("18_pg_num_pending_merge", "pool 1 pg_num 32, pg_num_pending 24 (merge in progress): ps >= 24 removed (the check uses pg_num_pending), primaries of the pool all removed (squid+)",
         dict(E, pg_upmap_items={(1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])], (1, 28): [(raw[(1, 28)][0], fresh((1, 28))[0])]},
              pg_upmap_primaries={(1, 5): raw[(1, 5)][1]}), pending)
    # 19 pool rule missing
    def drop_rule(rel, env, m, cbin, tag):
        m.pools[3].crush_rule = 77
        return m, cbin
    case("19_rule_missing", "pool 3 points to a non-existent crush rule: entries of that pool removed",
         dict(E, pg_upmap_items={(3, 1): [(raw[(3, 1)][0], free_other_rack((3, 1)))], (1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])]}), drop_rule)
    # 20 EC pool: hole in raw and NONE in upmap
    ec = raw[(2, 2)]
    case("20_ec_items", "EC pool: pair on a shard kept; pair with from=NONE (no hole in raw) is a no-op -> dropped; to=NONE kept",
         dict(E, pg_upmap_items={(2, 2): [(ec[0], fresh((2, 2))[0])], (2, 3): [(NONE, fresh((2, 3))[0])], (2, 4): [(raw[(2, 4)][1], NONE)]}), nochange)
    # 21 EC pool: size change makes pg_upmap length wrong
    case("21_pg_upmap_ec_size", "EC pg_upmap with 4 entries; pool size changed to 5: wrong length -> removed",
         dict(E, pg_upmap={(2, 5): [fresh((2, 5), False)[0], raw[(2, 5)][1], raw[(2, 5)][2], raw[(2, 5)][3]]}), ch_pool_size(2, 5))
    # 22 chooseleaf type osd rule: duplicates in one host are fine
    t3 = t.clone()
    t3.extra_rules = [rule_text(5, "rep_osd", "replicated", ["take default", "chooseleaf firstn 0 type osd", "emit"])]
    cb3 = {r: compile_crush(r, env, t3.render(), "hand3") for r in REL}
    pools3 = hand_pools() + [pool_dict(5, "rep_osd", REP, 3, 5, 16)]
    raw5 = C.osdmap_pgs("tentacle", build_osdmap("tentacle", env, "hand3.probe", cb3["tentacle"], 12, pools3), 5)
    r5 = raw5[0]["raw"]
    partner = [o for o in range(12) if o not in r5][0]
    case("22_osd_domain", "chooseleaf ... type osd: no failure-domain check; entry kept",
         dict(E, pg_upmap_items={(5, 0): [(r5[0], r5[1] ^ 1 if (r5[1] ^ 1) not in r5 else partner)]}), nochange, pools_=pools3, crush_bins=cb3)
    # 23 several take steps
    t4 = t.clone()
    t4.extra_rules = [rule_text(6, "two_takes", "replicated", ["take rack0", "chooseleaf firstn 1 type host", "emit", "take rack1", "chooseleaf firstn 1 type host", "emit"])]
    cb4 = {r: compile_crush(r, env, t4.render(), "hand4") for r in REL}
    pools4 = hand_pools() + [pool_dict(6, "two_takes", REP, 2, 6, 16)]
    raw6 = C.osdmap_pgs("tentacle", build_osdmap("tentacle", env, "hand4.probe", cb4["tentacle"], 12, pools4), 6)
    r6 = raw6[0]["raw"]
    in_rack2 = [o for o in range(8, 12)]
    in_rack0 = [o for o in range(0, 4) if o not in r6]
    case("23_two_takes", "rule with two take steps (rack0, rack1): moving a replica into rack2 (outside both roots) -> removed; into the other host of rack0 kept",
         dict(E, pg_upmap_items={(6, 0): [(r6[1], in_rack2[0])], (6, 1): [(raw6[1]["raw"][0], [o for o in range(0, 4) if o not in raw6[1]["raw"] and host_of[o] != host_of[raw6[1]["raw"][0]]][0])]}),
         nochange, pools_=pools4, crush_bins=cb4)
    # 24 device-class shadow root
    tc = hand_topo(classes=True)
    tc.extra_rules = []
    cbc = {r: compile_crush(r, env, tc.render(), "handc") for r in REL}
    poolsc = hand_pools() + [pool_dict(4, "rep_ssd", REP, 2, 3, 16)]
    rawc = C.osdmap_pgs("tentacle", build_osdmap("tentacle", env, "handc.probe", cbc["tentacle"], 12, poolsc), 4)
    rc = rawc[0]["raw"]
    hdd = [o for o in range(12) if o % 2 == 1]
    ssd_free = [o for o in range(0, 12, 2) if o not in rc and host_of[o] not in {host_of[x] for x in rc}]
    case("24_class_root", "pool on a class-ssd rule: replacing by a hdd OSD (outside the shadow root) -> removed; by another ssd kept",
         dict(E, pg_upmap_items={(4, 0): [(rc[0], hdd[(host_of[rc[0]] + 1) % 6 * 0 + 1])], (4, 1): [(rawc[1]["raw"][0], [o for o in range(0, 12, 2) if o not in rawc[1]["raw"] and host_of[o] not in {host_of[x] for x in rawc[1]["raw"]}][0])]}),
         nochange, pools_=poolsc, crush_bins=cbc)
    # 25 OSD id beyond max_osd as target
    case("25_target_unknown_osd", "pair target is an OSD id that is not in the map (>= max_osd): it is kept by the pair check but the crush weight map has no such OSD -> whole entry removed",
         dict(E, pg_upmap_items={(1, 24): [(raw[(1, 24)][0], 40)]}), nochange)
    # 26 non-existent OSD still in crush
    def destroy(rel, env, m, cbin, tag):
        o = fresh((1, 25))[0]
        m.osd_state[o] = 0
        return m, cbin
    o_ne = fresh((1, 25))[0]
    case("26_nonexistent_osd", "target OSD is destroyed (not exists) but still in crush with reweight 1: entry kept (existence is not checked)",
         dict(E, pg_upmap_items={(1, 25): [(raw[(1, 25)][0], o_ne)]}), destroy)
    # 08 choose-count check: "choose firstn 2 type rack; chooseleaf firstn 2 type host" with size 4
    t5 = t.clone()
    t5.extra_rules = [rule_text(7, "two_level", "replicated", ["take default", "choose firstn 2 type rack", "chooseleaf firstn 2 type host", "emit"])]
    cb5 = {r: compile_crush(r, env, t5.render(), "hand5") for r in REL}
    pools5 = hand_pools() + [pool_dict(7, "two_level", REP, 4, 7, 16)]
    raw7 = C.osdmap_pgs("tentacle", build_osdmap("tentacle", env, "hand5.probe", cb5["tentacle"], 12, pools5), 7)
    def third_rack_osd(pg):
        r = raw7[pg]["raw"]; racks = {rack_of[x] for x in r}
        return [o for o in range(12) if rack_of[o] not in racks][0], r
    o3, r3 = third_rack_osd(0)
    o4, r4 = third_rack_osd(1)
    inside = [o for o in range(12) if o not in r4 and rack_of[o] == rack_of[r4[0]] and host_of[o] not in {host_of[x] for x in r4}]
    case("08_choose_rack_count", "rule 'choose firstn 2 type rack; chooseleaf firstn 2 type host': a replica moved into a third rack -> removed; moved to the free host of its own rack (if any) kept",
         dict(E, pg_upmap_items=dict([((7, 0), [(r3[3], o3)])] + ([((7, 1), [(r4[1], inside[0])])] if inside else []))),
         nochange, pools_=pools5, crush_bins=cb5)
    # 27 hole in the raw set of an EC pool
    case("27_raw_hole", "EC pool whose raw set gets a hole (NONE) after OSDs 0-5 are marked out: its items entry is removed because the up list contains NONE",
         dict(E, pg_upmap_items={(2, 6): [(raw[(2, 6)][0], fresh((2, 6))[0])], (2, 7): [(raw[(2, 7)][1], fresh((2, 7))[0])]}),
         ch_out(tuple(range(6))))
    # 28 same PG: partially no-op items entry together with a valid pg_upmap
    pgx = (1, 26)
    lst = distinct_host_list(pgx)
    case("28_pg_upmap_and_items", "pg_upmap kept while an items pair on the same pg is a no-op after the replacement list is applied (source not in raw): the pair is judged against raw, not against the pg_upmap list",
         dict(E, pg_upmap={pgx: lst}, pg_upmap_items={pgx: [(lst[0], [o for o in range(12) if o not in lst and host_of[o] not in {host_of[x] for x in lst}][0])]}),
         nochange)
    # 29 pairs that have no effect in the application but pass every check
    h = raw[(1, 27)]
    case("29_noop_but_kept", "pair whose target is already in the raw set, and a swap [(a,b),(b,a)]: both pass the cleanup checks (source in raw, target not out) and are kept although applying them changes nothing",
         dict(E, pg_upmap_items={(1, 27): [(h[0], h[1])], (1, 29): [(raw[(1, 29)][0], raw[(1, 29)][1]), (raw[(1, 29)][1], raw[(1, 29)][0])]}), nochange)
    # 30 merge parent: pg_num 32, pg_num_pending 24 -> ps 24..31 merge into ps 8..15 (clear the top bit)
    case("30_merge_parent", "pg_num 32, pg_num_pending 24: PG 9 is the merge target of PG 25 -> its entry is removed even though 9 < pg_num_pending; PG 3 is not involved and is kept",
         dict(E, pg_upmap_items={(1, 9): [(raw[(1, 9)][0], fresh((1, 9))[0])], (1, 3): [(raw[(1, 3)][0], fresh((1, 3))[0])]}), pending)
    return out


# ---------------------------------------------------------------------------------------------
# rules that can pick the same OSD twice:
#   take rack A; chooseleaf firstn 1 type host; emit; take <root containing A>; chooseleaf firstn -1 type host; emit
# ---------------------------------------------------------------------------------------------
DUP_RULE_ID = 8
DUP_POOL = 5


def dup_rule(rack):
    return rule_text(DUP_RULE_ID, "dup_rule", "replicated",
                     [f"take {rack}", "chooseleaf firstn 1 type host", "emit", "take default", "chooseleaf firstn -1 type host", "emit"])


def dup_entries(raw_by_pg, host_of, nosd, dup_pgs):
    """Four entries on four PGs whose raw set repeats an OSD a (raw is [a, a, b] or [a, b, a]):
    (a) b -> t, t on a host not used by the PG: the repeated OSD stays twice in the list;
    (b) b -> s, s the sibling of a on a's host: a second OSD on the repeated OSD's host;
    (c) a -> t: replaces only the FIRST copy of the repeated OSD (pairs act on the first match);
    (d) a -> t1 and a -> t2 (t1, t2 on different hosts): the second pair finds the second copy, both copies are replaced."""
    out = {}
    for kind, pg in zip("abcd", dup_pgs):
        raw = raw_by_pg[pg]
        a = [o for o in raw if raw.count(o) > 1][0]
        b = [o for o in raw if o != a][0]
        used = {host_of[o] for o in raw}
        others = [o for o in range(nosd) if host_of[o] not in used]
        sib = [o for o in range(nosd) if host_of[o] == host_of[a] and o != a and o not in raw]
        if kind == "a":
            out[pg] = [(b, others[0])]
        elif kind == "b" and sib:
            out[pg] = [(b, sib[0])]
        elif kind == "c":
            out[pg] = [(a, others[0])]
        elif kind == "d":
            second = [o for o in others if host_of[o] != host_of[others[0]]]
            if second:
                out[pg] = [(a, others[0]), (a, second[0])]
    return out


def find_dup_pgs(raw_by_pg, n=3):
    return [pg for pg, r in sorted(raw_by_pg.items()) if len([x for x in r if x != NONE]) != len(set(r))][:n]


def dup_hand_cases(env):
    t = hand_topo()
    t.extra_rules = [dup_rule("rack0")]
    cb = {r: compile_crush(r, env, t.render(), "handdup") for r in REL}
    pools = hand_pools() + [pool_dict(DUP_POOL, "dup", REP, 3, DUP_RULE_ID, 64)]
    host_of = {o: o // 2 for o in range(12)}
    probe = build_osdmap("tentacle", env, "handdup.probe", cb["tentacle"], 12, pools)
    raw = {(DUP_POOL, ps): v["raw"] for ps, v in C.osdmap_pgs("tentacle", probe, DUP_POOL).items()}
    dups = find_dup_pgs(raw, 4)
    assert len(dups) == 4, dups
    items = dup_entries(raw, host_of, 12, dups)
    E = dict(pg_upmap={}, pg_upmap_items=items, pg_upmap_primaries={})
    tgt = items[dups[0]][0][1]  # target of entry a
    out = []
    def case(cid, desc, change):
        out.append(run_scenario(env, "hand_" + cid, "hand", desc, cb, 12, pools, E, change))
    base = ("rule 'take rack0; chooseleaf firstn 1 type host; emit; take default; chooseleaf firstn -1 type host; emit' (pool 5, size 3) repeats an OSD in the raw set; "
            "entries: (a) the non-repeated third member moved to another host (the repeated OSD stays twice), (b) the third member moved to the sibling of the repeated OSD (same host), "
            "(c) one pair replacing the repeated OSD (only its first copy), (d) two pairs replacing both copies (the first copy is the rack-A pick: leaving rack A fails the take-subtree test). ")
    case("dup_01_nochange", base + "No change.", ch_out(()))
    case("dup_02_mark_out", base + f"osd.{tgt} (target of entry a) marked out.", ch_out((tgt,)))
    rep_osd = [o for o in raw[dups[3]] if raw[dups[3]].count(o) > 1][0]
    case("dup_03_crush_weight", base + f"crush weight of osd.{rep_osd} (the repeated OSD of entry d) set to 0.", ch_crushtool("--reweight-item", f"osd.{rep_osd}", "0"))
    return out


def dup_cluster_case(env, seed, change_kind):
    topo = make_topo(seed, classes=False)
    topo.extra_rules = [dup_rule(topo.racks[0]["name"])]
    pools = cluster_pools(topo) + [pool_dict(DUP_POOL, "dup", REP, 3, DUP_RULE_ID, 64)]
    nosd = topo.max_osd
    cb = {r: compile_crush(r, env, topo.render(), f"cd{seed}") for r in REL}
    tables = balanced_tables(env, f"cd{seed}.{change_kind}", cb["tentacle"], nosd, pools, primaries=False)
    host_of = {o: h["id"] for h in topo.hosts() for o, _ in h["osds"]}
    probe = build_osdmap("tentacle", env, f"cd{seed}.probe", cb["tentacle"], nosd, pools)
    raw = {(DUP_POOL, ps): v["raw"] for ps, v in C.osdmap_pgs("tentacle", probe, DUP_POOL).items()}
    dups = find_dup_pgs(raw, 4)
    assert len(dups) == 4, (seed, dups)
    items = dup_entries(raw, host_of, nosd, dups)
    for pg in [k for k in tables["pg_upmap_items"] if k[0] == DUP_POOL]:
        del tables["pg_upmap_items"][pg]       # the repeated-OSD entries below replace whatever the balancer did on this pool
    tables["pg_upmap_items"].update(items)
    first_target = items[dups[0]][0][1]
    c_osd = [o for o in raw[dups[3]] if raw[dups[3]].count(o) > 1][0]
    if change_kind == "out":
        change, desc = ch_out((first_target,)), f"osd.{first_target} (target of the repeated-OSD entry a) marked out"
    else:
        change, desc = ch_crushtool("--reweight-item", f"osd.{c_osd}", "0"), f"crush weight of osd.{c_osd} (repeated OSD of entry d) set to 0"
    return run_scenario(env, f"dup_{seed:02d}_{change_kind}", "dup", "repeated OSD rule (see SPEC 18.4); " + desc, cb, nosd, pools, tables, change)


# ---------------------------------------------------------------------------------------------
# effects of crush edits (answers to: what do reweight / move do to ancestors, shadow trees, weight sets)
# ---------------------------------------------------------------------------------------------
def bucket_view(d):
    return {b["name"]: dict(id=b["id"], weight=b["weight"], alg=b["alg"], items=[[i["id"], i["weight"]] for i in b["items"]])
            for b in d["buckets"]}


def effects(env):
    out = {}
    t = make_topo(3, classes=True)
    text = t.render()
    # weight sets: add a choose_args with two positions on every non-shadow bucket via re-render
    d0 = None
    base = compile_crush("tentacle", env, text, "eff_base")
    d = C.crush_dump("tentacle", base)
    blocks = []
    for b in d["buckets"]:
        if "~" in b["name"]:
            continue
        rows_ = []
        for pos in range(2):
            rows_.append("      [ " + " ".join(f"{i['weight'] / 65536 * (1.0 if pos == 0 else 0.75):.5f}" for i in b["items"]) + " ]")
        blocks.append("  {\n    bucket_id %d\n    weight_set [\n%s\n    ]\n  }" % (b["id"], "\n".join(rows_)))
    ca = "choose_args 0 {\n" + "\n".join(blocks) + "\n}\n"
    withca = compile_crush("tentacle", env, text + ca, "eff_ca")
    dump0 = C.crush_dump("tentacle", withca)
    victim = [i["id"] for b in d["buckets"] if b["name"] == "host00" for i in b["items"]][0]

    def snap(dd):
        return dict(buckets=bucket_view(dd), choose_args={k: {str(a["bucket_id"]): a.get("weight_set") for a in v} for k, v in dd.get("choose_args", {}).items()})

    for rel in REL:
        r = {}
        rw = crushtool_edit(rel, env, withca, f"eff_rw_{victim}", "--reweight-item", f"osd.{victim}", "0.5")
        r["reweight_osd"] = dict(osd=victim, new_weight=0.5, before=snap(dump0), after=snap(C.crush_dump(rel, rw)))
        mv = crushtool_edit(rel, env, withca, "eff_mv", "--move", "host00", "--loc", "rack", "rack1")
        r["move_host"] = dict(host="host00", to="rack1", before=snap(dump0), after=snap(C.crush_dump(rel, mv)))
        out[rel] = r
    return out


def summarize_effects(eff):
    """Reduce to the differences that matter; also check that the three releases agree."""
    assert eff["reef"] == eff["squid"] == eff["tentacle"], "crush edit effects differ between releases"
    e = eff["tentacle"]
    res = {}
    for name, x in e.items():
        bb, ba = x["before"]["buckets"], x["after"]["buckets"]
        changed = {}
        for n in sorted(set(bb) | set(ba)):
            if bb.get(n) != ba.get(n):
                changed[n] = dict(before=bb.get(n), after=ba.get(n))
        ca_b, ca_a = x["before"]["choose_args"], x["after"]["choose_args"]
        cchanged = {}
        for k in ca_a:
            for bid, ws in ca_a[k].items():
                if ca_b.get(k, {}).get(bid) != ws:
                    cchanged[bid] = dict(before=ca_b.get(k, {}).get(bid), after=ws)
        res[name] = dict(params={k: v for k, v in x.items() if k not in ("before", "after")}, bucket_changes=changed,
                         choose_args_changes_by_bucket_id=cchanged,
                         shadow_bucket_ids_before={n: b["id"] for n, b in bb.items() if "~" in n},
                         shadow_bucket_ids_after={n: b["id"] for n, b in ba.items() if "~" in n},
                         choose_args_present_for_shadow_buckets_after=sorted(
                             {bid for k in ca_a for bid in ca_a[k]} & {str(b["id"]) for n, b in ba.items() if "~" in n}))
    return res


# ---------------------------------------------------------------------------------------------
def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("outdir")
    ap.add_argument("--workdir", default="/tmp/ceph/w_upmap")
    ap.add_argument("--part", default="all", choices=["clusters", "hand", "dup", "effects", "index", "all"])
    ap.add_argument("--only", default=None, help="substring filter on case ids (debugging)")
    a = ap.parse_args()
    env = Env(a.workdir)
    os.makedirs(a.outdir, exist_ok=True)
    versions = {r: C.version(r) for r in REL}
    index = []

    def dump(path, obj):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            json.dump(obj, f, separators=(",", ":"))
        return os.path.getsize(path)

    if a.part in ("clusters", "all"):
        seeds = list(range(1, 8))
        n = 0
        for kind in KINDS:
            for variant in range(7):
                seed = seeds[variant] + KINDS.index(kind) * 10
                cid = f"{kind}_{seed:02d}_{variant}"
                if a.only and a.only not in cid:
                    continue
                doc = build_cluster_case(env, seed, kind, variant)
                doc["tool_versions"] = versions
                sz = dump(os.path.join(a.outdir, "clusters", kind, doc["id"] + ".json"), doc)
                index.append(dict(id=doc["id"], kind=kind, bytes=sz, entries_before=doc["upmap_entries_before"], commands=len(doc["cleanup_commands"])))
                n += 1
                print(doc["id"], sz, "entries", doc["upmap_entries_before"], "cmds", len(doc["cleanup_commands"]), flush=True)
    if a.part in ("hand", "all"):
        for doc in hand_cases(env):
            doc["tool_versions"] = versions
            sz = dump(os.path.join(a.outdir, "hand", doc["id"] + ".json"), doc)
            index.append(dict(id=doc["id"], kind="hand", bytes=sz, entries_before=doc["upmap_entries_before"], commands=len(doc["cleanup_commands"])))
            print(doc["id"], sz, "entries", doc["upmap_entries_before"], "cmds", doc["cleanup_commands"], flush=True)
    if a.part in ("dup", "all"):
        docs = [(os.path.join("hand", d["id"] + ".json"), d, "hand") for d in dup_hand_cases(env)]
        for seed in (1, 2):
            for ck in ("out", "crush_weight"):
                docs.append((None, dup_cluster_case(env, seed, ck), "dup"))
        for rel_path, doc, k in docs:
            doc["tool_versions"] = versions
            rp = rel_path or os.path.join("clusters", "dup", doc["id"] + ".json")
            sz = dump(os.path.join(a.outdir, rp), doc)
            index.append(dict(id=doc["id"], kind=k if k == "hand" else "dup", bytes=sz, entries_before=doc["upmap_entries_before"], commands=len(doc["cleanup_commands"])))
            print(doc["id"], sz, doc["cleanup_commands"], flush=True)
    if a.part in ("effects", "all"):
        eff = summarize_effects(effects(env))
        eff["tool_versions"] = versions
        dump(os.path.join(a.outdir, "crush_edit_effects.json"), eff)
    if index or a.part == "index":
        ip = os.path.join(a.outdir, "index.json")
        old = json.load(open(ip))["cases"] if os.path.exists(ip) else []
        ids = {c["id"] for c in index}
        merged = [c for c in old if c["id"] not in ids] + index
        merged.sort(key=lambda c: (c["kind"] == "hand", c["id"]))
        hashes = {}
        for r in REL:
            hashes[r] = {n: hashlib.sha256(open(C.tool(r, n), "rb").read()).hexdigest() for n in ("crushtool", "osdmaptool")}
            hashes[r]["libceph-common.so.2"] = hashlib.sha256(open(f"{C.ROOT}/{r}/usr/lib/ceph/libceph-common.so.2", "rb").read()).hexdigest()
        dump(ip, dict(
            generated_by="docs/placement/tools/gen_upmap_cleanup.py <outdir> --part all   (python3; official packages from docs/placement/tools/fetch_ceph.sh)",
            package_checksums="docs/placement/tools/PACKAGES.sha256 (sha256 of the .deb files)",
            tool_versions=versions, binary_sha256=hashes,
            format=("Every case file has: id, kind, description, upmap_entries_before, cleanup_commands (what the official cleanup code prints for the "
                    "after_change map; the same for squid and tentacle), second_cleanup_pass_commands (always [] : cleanup is idempotent), reef_differs "
                    "(null or the commands/maps where reef differs), states.{before,after_change,after_cleanup}, crush_dump_before, crush_dump_after_change "
                    "('same_as_before' when unchanged). states.before: osd_dump/osd_tree (trimmed to the fields the loader needs; the PG ids and tables are in the "
                    "real dump format), pools = {pool: {pg_num, sha256 of the canonical text of ALL PGs}} (canonical line: '<pool>.<ps hex> [raw,raw_primary,up,up_primary,acting,"
                    "acting_primary]' compact JSON, lines sorted by ps, joined by LF, no trailing LF), rows_of_pgs_with_upmap_entries = explicit rows of every PG that has an "
                    "upmap entry before or after the change. states.after_change: full trimmed osd_dump, osd_tree ('same_as_before' when equal), pools, "
                    "rows_that_differ_from_before (only for PGs that have upmap entries). states.after_cleanup: only the three upmap tables (the rest of the dump "
                    "equals after_change), osd_tree 'same_as_after_change', pools, rows_that_differ_from_after_change. 'after_change' is the map the monitor "
                    "holds in memory after applying the pending incremental and before cleaning; 'after_cleanup' is the map of the new epoch. crush dumps are "
                    "in 'osd crush dump' format."),
            cases=merged))

if __name__ == "__main__":
    main()
