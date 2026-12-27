# CRUSH placement specification package (for the Go implementer)

Read in this order: `SPEC.md` → `JSON_INPUTS.md` → `ACCEPTANCE.md`. `PROVENANCE.md` is for the project owner. Do **not** read Ceph source; everything needed is here.

Layout
* `data/ln_ll_table.json` — the 256 `LL` constants (SPEC 6.3; licensing note in PROVENANCE).
* `vectors/` — compact JSON (4.0 MB): `maps/` (text crush maps + their `osd crush dump` JSON), `crush/` (mappings), `osdmaps/` (full pipeline fixtures), `intermediate/` (hash, ln, straw2, object→pg, checks), `legacy/` (not specified, for later).
* `tools/` — generators/checkers. Not needed to implement; needed to regenerate.

Regenerate (needs python3, curl, dpkg-deb; ≈ 700 MB in `/tmp/ceph`; ~10 min):
```
tools/fetch_ceph.sh                 # official reef 18.2.8, squid 19.2.8, tentacle 20.2.6 below /tmp/ceph, nothing installed
tools/regenerate_all.sh             # writes ../vectors-regenerated; compare with `diff -r`
python3 tools/verify_ln.py /tmp/ceph/{reef,squid,tentacle}/usr/lib/ceph/libceph-common.so.2
LD_LIBRARY_PATH=… python3 tools/ln_check.py tentacle data/ln_ll_table.json     # see header of the script
```
Each vector file records tool versions, the exact commands (`command` / `generated_by`) and the releases compared; a file is written only if all releases agree (the one deliberate exception, balancer choices, is handled in `gen_vectors.py part_osdmaps`). Scenario definitions: `tools/gen_maps.py`, `tools/gen_osdmaps.py` (deterministic). Mapping files were produced with `crushtool -i <map> --test --show-mappings …`; PG files with `osdmaptool --test-map-pgs-dump-all --pool N`; fixtures were built by `osdmaptool --createsimple N` + `tools/osdmap_edit.py` (crush map, pools, OSD states, temps, upmaps). The editor's output is always loaded by the official tool.

Checks run (details in SPEC 6.4): formulas vs library tables (3 releases); 11,638 in-library near-tie decisions (squid, tentacle) 0 mismatches; 128,256 crush mappings + 3×11 pools of PGs equal across releases; the author's private model (written from the behaviour, not delivered) reproduced everything.

## Open points (not defined exactly or not verified)
1. `LL` constants: no formula; legal decision needed (PROVENANCE).
2. Namespace (`ns 0x1f name`), locator key and explicit locator hash rules: source-only (tools accept plain names).
3. Reweight of non-existent OSDs only visible in `osd tree`.
4. choose_args weights through JSON are float32 (JSON_INPUTS 5); exact weights need the binary map.
5. Malformed maps: reference crashes; engine must validate (R6); behaviour not specified.
6. Not run: reef in-process library checks (library lacks exported work-size symbol; covered through crushtool), other point releases, Quincy and older, MSR, EC-optimization pools' acting, legacy buckets, permutation fallback.
7. `osd dump` flag/field names beyond those used are not specified; `pg_num` splitting/merging transients (`pg_num_pending`) are ignored.
8. Performance targets are derived from the C tool, not from a Go prototype.

The work was not attacked by an independent reviewer. Risks I see: errors in prose of SPEC §9/§10 (the model I verified is not the text; recommended: the implementer's first run of `crush/*` and `osdmaps/*` vectors is the real test), and the LL licensing question.
