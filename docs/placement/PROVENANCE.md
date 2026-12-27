# Provenance log

Author: specification agent `CrushSpecification`. No cluster of any kind was contacted; the production hosts named by the user's rule were never touched. Official binaries ran only locally, from `/tmp/ceph` (RAM disk, removable with `rm -rf /tmp/ceph`; nothing installed on the system).

## Ceph material (LGPL-2.1 or LGPL-3 unless noted) — read for understanding only

Source fetched from `raw.githubusercontent.com/ceph/ceph` at tags `v18.2.8`, `v19.2.8`, `v20.2.6` (read, not copied; deleted with `/tmp`):

| file | licence | what was taken |
|---|---|---|
| `src/crush/mapper.c`, `mapper.h` | LGPL | behaviour of bucket choice, firstn/indep retry logic, rule step semantics, `is_out`; diff showed non-MSR logic identical in all three tags |
| `src/crush/hash.c`, `hash.h` | LGPL | which mixes in which order form `crush_hash32_N` (stated as facts in SPEC §4; verified by 500 black-box vectors) |
| `src/crush/crush_ln_table.h` | LGPL | the formulas stated in its comments; used to understand and verify tables. Tables identical in all three tags |
| `src/crush/crush.h`, `builder.c`, `builder.h`, `crush.c` | LGPL | rule op numbers, struct layout needed to drive the library in-process, builder entry points |
| `src/crush/CrushWrapper.cc/.h`, `CrushCompiler.cc`, `CrushTester.cc` | LGPL | JSON dump layouts, choose_args fallback, shadow-tree construction, tester behaviour (always choose_args index 0; `--pool-id` hashes x) |
| `src/osd/OSDMap.cc` | LGPL | pg→up/acting pipeline, upmap, affinity, temp; Reef = Squid, Tentacle adds EC-optimization re-ordering of pg_temp; encoding order (for the fixture editor) |
| `src/osd/osd_types.cc/.h` | LGPL | pool flags, masks, pps, hash_key (namespace rule: source-only) |
| `src/common/ceph_hash.cc` | **public domain** (see below) | rjenkins and linux string hash |
| `src/include/rados.h` | LGPL **except `ceph_stable_mod`, public domain** | stable_mod; pool/OSD constants |
| `src/include/ceph_hash.h` | LGPL (declarations only) | hash type numbers |

Public-domain checks performed:
* `ceph_hash.cc`: the file comment reads "Robert Jenkin's hash function … This is in the public domain." and `COPYING` (v20.2.6) lists `src/include/ceph_hash.cc` (stale path of the same file) with "License: Public domain". Consequence: SPEC §2.1 may reproduce the rjenkins and linux string hashes in full.
* `ceph_stable_mod`: the comment in `rados.h` says "This function is released to the public domain by the author" and COPYING says "src/include/rados.h, except ceph_stable_mod(), which is public domain". SPEC §2.2 reproduces it.
* Everything else is treated as LGPL. SPEC §4 gives `H1..H5` as a table of Jenkins mix applications (the `mix` function itself is Bob Jenkins' public-domain code); the combination of constants and order is a compatibility fact, also confirmed black-box.

Documentation: none read beyond source comments.

## Binaries (executed, not read)

Downloaded from `download.ceph.com/debian-{reef,squid,tentacle}/pool/main/c/ceph/` and extracted with `dpkg-deb -x` (packages `ceph-base ceph-common librados2 libcephfs2 librbd1 libradosstriper1`), plus run-time libraries `libfmt8`, `libthrift-0.16.0` (Ubuntu), `libthrift-0.17.0` (Debian). SHA-256 of every package: `tools/PACKAGES.sha256`. Versions reported by the tools: 18.2.8 `efac5a54607c13fa50d4822e50242b86e6e446df` (reef), 19.2.8 `ebce2c3675aed40eb2fbcef1552c953a3c6430c0` (squid), 20.2.6 `93037348b1a1afd7601232d52dd4748e7f9c75f5` (tentacle). Reef is the jammy build; squid and tentacle bookworm builds.

Things taken from running them: all vectors in `vectors/`; JSON layouts; the `LL` table (located in each library's read-only data by searching for the formula-built block; the bytes are identical in the three libraries).

## The `LL` constants — licensing note (decision needed)

`data/ln_ll_table.json` holds 256 integers that determine placements and have no formula. They are numeric facts of the on-disk/on-wire placement function, extracted from the binary library's data, not copied as source text; the file contains no code or comments. Whether a table of constants of an LGPL work may sit in an Apache-2.0 repository is a legal question that this document cannot settle. If the owner decides against shipping it, the implementer can still recover the table from behaviour only by a search against `intermediate/ln_check` style oracles, which needs the official library; there is no other route.

## Tools written by the author (new code, no Ceph text)

`tools/*.py`, `*.sh`. `osdmap_edit.py` re-encodes the client section of an OSDMap (format learned from the encode function in OSDMap.cc, round-trip identical bytes verified for all three releases). A private verification model (Python, written from the behaviour; **not delivered**) cross-checked the specification against all vectors.

Temporary files: `/tmp/ceph` (≈ 700 MB) — delete when done.
