# CRUSH / OSDMap placement – behavioural specification (version 1)

Status: clean-room specification. It describes the observable behaviour of the placement computation of Ceph Reef (18.2.x), Squid (19.2.x) and Tentacle (20.2.x) in the author's own words, with mathematics and tables of observed results. It contains no Ceph source text. Numeric facts needed for compatibility (hash mixing steps, one table of 256 constants) are stated as facts; see section 6.3 and `PROVENANCE.md` for the one place where this matters legally.

Everything in this document that is marked **[verified]** was checked against the output of the official `crushtool`, `osdmaptool` or the official library for all three releases (`README.md` lists the commands). Everything marked **[source-only]** was derived by reading and could not be exercised with the available binaries. Anything not marked is a definition.

## 0. Conventions

* `u32` means unsigned 32-bit arithmetic: all additions, subtractions and left shifts wrap modulo 2^32; right shifts are logical. `s64` is signed 64-bit.
* `⌊a/b⌋` is floor division of non-negative numbers. `trunc(a/b)` is division rounded **toward zero** (so `trunc(-7/2) = -3`).
* Weights are 16.16 fixed point integers ("raw weight"): `1.0 = 0x10000 = 65536`.
* `NONE = 0x7fffffff` marks "no OSD in this position" (a hole). `UNDEF = 0x7ffffffe` is an internal marker that never escapes (section 10).
* A *bucket id* is a negative integer, a *device id* (OSD id) is a non-negative integer. Bucket `-1-i` is stored at index `i`.
* "Item" means a device or a bucket. The *type* of a device is `0`; the type of a bucket is its `type_id`.

Pipeline for one object, in order (each box is a section):

```
object name --(2)--> pg number --(3)--> placement seed x --(8..13, CRUSH)--> raw OSD list
   --(14.1)--> remove non-existent --(14.2)--> upmap --(14.3)--> up (drop down OSDs) --(14.4)--> primary affinity
   --(14.5)--> pg_temp / primary_temp --> acting
```

## 1. Scope of version 1 and what it refuses

Version 1 computes `raw`, `up`, `up_primary`, `acting`, `acting_primary` for every PG of every replicated (pool type 1) and erasure-coded (pool type 3) pool, from the JSON documents described in `JSON_INPUTS.md`.

Version 1 **refuses** (returns an explicit "unsupported" error for the affected pool or rule; never a guess):

| # | Condition | Detection (JSON) | Reason |
|---|---|---|---|
| R1 | Bucket algorithm other than `straw2` in any bucket reachable from a rule's `take` (`uniform`, `list`, `tree`, `straw`) | `buckets[].alg` | Their selection depends on internal values (straw lengths, running sums, tree node weights) that the dump does not contain and that depend on `straw_calc_version` and on the order in which items were added. Modern clusters use `straw2` only; clusters upgraded from pre-2015 releases may still contain `straw`. Vectors for a later version are in `vectors/legacy/`. |
| R2 | `choose_local_fallback_tries` ≠ 0 (tunable) or a `set_choose_local_fallback_tries` step with a positive value | `tunables`, rule steps | Requires the per-bucket random permutation used by uniform buckets. Only the pre-2013 "argonaut" profile sets it. `choose_local_tries` > 0 **is** supported (section 9). |
| R3 | Rule type 4 or 5 (MSR), or steps `choosemsr` (op 16), `set_msr_descents` (14), `set_msr_collision_tries` (15) | `rules[].type` ∈ {4,5}; step ops | A different selection algorithm (Squid and newer) that retries whole descents; not specified here, no vectors. A pool that uses such a rule is "unsupported"; other pools are unaffected. |
| R4 | Bucket `hash` ≠ `rjenkins1` | `buckets[].hash` | Any other value makes the real code return 0 for every hash. Never seen in practice. |
| R5 | Rule step with an opcode outside {0 noop,1,2,3,4,6,7,8,9,10,11,12,13} | rule steps | The reference ignores unknown steps silently; a silent ignore would hide a rule we do not understand. |
| R6 | Pool type other than 1 or 3; pool whose `crush_rule` does not exist in the map; reachable bucket id or item that is missing from the dump | `pools[]`, `rules[]` | The reference dereferences a null pointer or aborts. The engine must validate and report instead. |
| R7 | **Acting** (not raw/up) of a pool with the EC-optimizations flag (bit 19, value 524288, of pool `flags`, Tentacle only) when `pg_temp` exists for that PG | `pools[].flags` | Tentacle re-orders `pg_temp` shards for these pools; not specified and not verified. `raw` and `up` are unaffected and still computed. |

Supported but unusual, with a warning recommended: straw2 item weights ≥ 2^31 (section 6.5), choose_args weights ≥ 256.0 read from JSON (float32 rounding, `JSON_INPUTS.md` 2.6), pools with `pg_num_pending` ≠ `pg_num` (ignored).

## 2. Object name to placement group

### 2.1 String hash

A pool has `object_hash`: `2` = `rjenkins`, `1` = `linux` (dcache). Any other value: refuse the pool. The hash input is a byte string (UTF-8 bytes of the name; no terminator).

**Final input string.** Let `name` be the object name, `key` the locator key (empty if none), `ns` the namespace (empty if none).
`subject = key` if `key` is non-empty, otherwise `name`.
If `ns` is empty the hashed bytes are `subject`; otherwise they are `ns ‖ 0x1f ‖ subject` (byte 0x1f, "unit separator"). **[source-only]** (the available tools only accept plain names; plain names are **[verified]**, `vectors/intermediate/object_to_pg.json`).
If the object locator carries an explicit hash value `h ≥ 0`, no string hash is computed: the raw seed is `h` itself. **[source-only]**

**rjenkins** (Bob Jenkins' "lookup2", public domain; the notice in the reference file and the project's COPYING were checked, see `PROVENANCE.md`):

```
mix(a,b,c):   a-=b; a-=c; a^=c>>13;   b-=c; b-=a; b^=a<<8;    c-=a; c-=b; c^=b>>13;
              a-=b; a-=c; a^=c>>12;   b-=c; b-=a; b^=a<<16;   c-=a; c-=b; c^=b>>5;
              a-=b; a-=c; a^=c>>3;    b-=c; b-=a; b^=a<<10;   c-=a; c-=b; c^=b>>15      (all u32)
```

State `a = b = 0x9e3779b9`, `c = 0`. Let `L` be the byte length. While at least 12 bytes remain: `a += LE32(bytes 0..3)`, `b += LE32(bytes 4..7)`, `c += LE32(bytes 8..11)`, `mix(a,b,c)`, advance 12 bytes. For the final `R` (0..11) bytes: `c += L` (the **total** length), then add the remaining bytes little-endian: bytes 0..3 into `a` (byte i shifted by 8i), bytes 4..7 into `b` likewise, bytes 8..10 into `c` shifted by 8, 16, 24 (the lowest byte of `c` is reserved for the length). Then `mix(a,b,c)`; the hash is `c`. **[verified]** `vectors/intermediate/hash.json`.

**linux dcache**: `h = 0`; for each byte `ch` (as unsigned): `h = (h + (ch << 4) + (ch >> 4)) * 11` (u32). **[verified]**

### 2.2 Placement group number

`pg_num` and `pgp_num` (JSON `pg_placement_num`) are the pool's current counts. Define

```
mask(n)       = 2^(bit length of (n-1)) - 1          (mask(1) = 0, mask(2) = 1, mask(3) = 3, mask(100) = 127, mask(1024) = 1023, mask(1025) = 2047)
stable_mod(x, n, mask) = (x & mask) if (x & mask) < n else (x & (mask >> 1))
pg(name) = stable_mod(hash, pg_num, mask(pg_num))
```

`stable_mod` is released to the public domain by its author (notice quoted in `PROVENANCE.md`). The property it provides: growing `n` by splitting moves only the PGs that are split. PG ids with `ps ≥ pg_num` do not exist; an engine must not map them. **[verified]** 444 object/pool combinations (pg_num 1, 2, 3, 5, 12, 100, 128, 1000, 1024, 4097; both hash types), 0 mismatches.

A PG id is written `<pool>.<ps in lowercase hex without leading zeros>` (for example `1.a`, `1.10`).

## 3. Placement group to placement seed

```
s = stable_mod(ps, pgp_num, mask(pgp_num))
x = H2(s, pool_id)                 if the pool flag HASHPSPOOL (bit 0 of flags, value 1) is set     (all pools created since 2013)
x = (s + pool_id) mod 2^32         otherwise (legacy pools)
```

`H2` is the two-argument integer hash of section 4; `pool_id` is taken modulo 2^32. `x` is the input of every CRUSH computation for the PG. When `pgp_num < pg_num`, several PGs share a seed and therefore a mapping. **[verified]** end-to-end by all `osdmaps/*.expected.json` (pools 4 = legacy flag, 8 = `pgp_num < pg_num`, 3 = non power of two).

## 4. Integer hash

All CRUSH decisions use one family of 32-bit hash functions "rjenkins1" (bucket `hash` field value 0). `H1..H5` take 1..5 `u32` arguments. Version 1 needs `H2` and `H3`; `H4`, `H5` are only used by legacy bucket types and are listed for completeness.

Let `mix` be the function of section 2.1. Constants: `K = 1315423911`, `X0 = 231232`, `Y0 = 1232`. For `Hn(a1..an)`: initialise `h = K ^ a1 ^ … ^ an`, `x = X0`, `y = Y0`, then apply `mix` to the following ordered triples, each triple given as (first, second, third) where the *third* variable is always `h`, and each call replaces all three variables with its outputs. The first two variables of every triple are the (updated) variables named in the table; `h` is the result.

| n | sequence of mixed pairs, each followed by `h` as the third argument |
|---|---|
| 1 | (b,x), (y,a)  with `b` initialised to `a1` and the name `a` = `a1` |
| 2 | (a,b), (x,a), (b,y) |
| 3 | (a,b), (c,x), (y,a), (b,x), (y,c) |
| 4 | (a,b), (c,d), (a,x), (y,b), (c,x), (y,d) |
| 5 | (a,b), (c,d), (e,x), (y,a), (b,x), (y,c), (d,x), (y,e) |

(`a..e` are `a1..a5`.) Examples **[verified]**: `H2(1,2)=3079532188`, `H3(1,2,3)=1935332395`, `H3(0,0,0)=2050749362`, `H2(0,0)=430787817`, `H1(0)=398764043`, `H4(1,2,3,4)=1768759062`, `H5(1,2,3,4,5)=1262657953`. 130 hash and 79 string-hash vectors in `vectors/intermediate/hash.json` (identical for reef, squid, tentacle).

Negative bucket ids are converted to `u32` (two's complement) before hashing.

## 5. Map model

A *CRUSH map* has: devices (id ≥ 0, optional device class), types (id → name), buckets (id < 0, name, type id, algorithm, hash, ordered item list with raw weights), rules, tunables and optional choose_args. `max_devices` = number of entries in `devices` (one more than the highest device id).

* **Item order matters**: ties are broken by position (6.1) and the position index addresses `choose_args`.
* **Item weights belong to the parent**: the weight of an item in a bucket is the number stored in *that bucket's* item list. It is not recomputed from the child. (A map may contain inconsistent sums; the reference uses the stored numbers. The same device appears with its own weight in every bucket that lists it, including shadow buckets.)
* **Shadow buckets** (device classes, section 13) are ordinary buckets and appear in the dump with `~` in their name. Rules that mention a class `take` the shadow root by id. The engine treats them like any other bucket.
* Bucket and device ids enter the hash (straw2 hashes the item id). Therefore **shadow bucket ids are part of the result** and cannot be re-derived: use the ids of the dump.

## 6. straw2 selection

### 6.1 Definition

Input: bucket `b` with items `i = 0..n-1`, input `x`, replica number `r` (a `u32`; negative values do not occur), and a *position* `p` (the number of items already selected by the calling step, section 8–10).

For every item `i`:
* `id_i` = the item id, or the `ids[i]` entry of the active choose_args for this bucket if there is one (section 12). Only the hash sees `id_i`; the returned item is always the bucket's own item `i`.
* `w_i` = the raw weight from the active choose_args weight set (section 12) or else the bucket's stored item weight. `w_i` is interpreted as a **signed 32-bit** integer (6.5).
* If `w_i = 0` then `draw_i = -2^63` (the smallest s64).
* Otherwise `u_i = H3(x, id_i, r) & 0xffff`, `L_i = ln(u_i) − 2^48` (a value in `[-2^48, -2^28]`, always ≤ 0, see 6.2), and `draw_i = trunc(L_i / w_i)`.

The bucket returns the item with the **largest** `draw_i`; among equal draws the **lowest index** wins (so a bucket whose weights are all zero returns item 0). **[verified]** `vectors/intermediate/straw2_two_item_decisions.json` (520 decisions incl. zero weights), `maps/edge`.

Meaning: `ln(u)/2^44` approximates `log2(u+1)`; `L/w` is a (negative) exponential variate divided by the weight, so the item with the largest draw is chosen with probability proportional to `w_i` (Gumbel/exponential-race selection), and removing or reweighting one item only moves PGs to/from that item.

### 6.2 The fixed-point logarithm `ln(u)`, `u ∈ [0, 65535]`

Define `v = u + 1 ∈ [1, 65536]`.
1. Let `e = floor(log2 v)` if `v < 2^15`, else `e = 15`. Let `v' = v · 2^(15−e)` if `v < 2^15`, else `v' = v`. So `2^15 ≤ v' ≤ 2^16`, and `v' = 2^16` happens only for `u = 65535`.
2. `k = (v' >> 8) − 128 ∈ [0, 128]`.
3. `t = ⌊ v' · RH[k] / 2^48 ⌋`, `j = t mod 256 ∈ [0, 255]`.
4. `ln(u) = e·2^44 + ⌊ (LH[k] + LL[j]) / 16 ⌋`.

Tables (exact real-number arithmetic, then the stated rounding):

| table | size | definition |
|---|---|---|
| `RH[k]` | 129 | `ceil( 2^48 · 128 / (128 + k) )` |
| `LH[k]` | 129 | `floor( 2^48 · log2(1 + k/128) )` for `k = 0..127`; **`LH[128] = 2^48 − 2^32 = 0x0000ffff00000000`** (not `2^48`) |
| `LL[j]` | 256 | data file `data/ln_ll_table.json` (6.3) |

Consequences: `ln(0) = 0`, `ln(1) = 2^44`, `ln(32767) = 15·2^44`, `ln(65535) = 0xfffff0000000 = 2^48 − 2^28`. Hence `L = ln(u) − 2^48` lies in `[−2^48, −2^28]`.

Examples **[verified]** (`vectors/intermediate/ln.json` has 296 values and the sha256 of all 65,536): `ln(0)=0`, `ln(1)=17592186044416`, `ln(2)=27882955186109`, `ln(3)=35184372088832`, `ln(255)=140737488355328`, `ln(256)=140836779814266`, `ln(32768)=263883565195424`, `ln(65534)=281474932780304`, `ln(65535)=281474708275200`.

### 6.3 `LL` has no closed form (and why it is shipped as data)

`LL[j]` is *intended* to be `2^48·log2(1 + j/2^15)` but the 256 numbers in use are not that. Comparing with the exact value: 212 entries equal `floor(exact) + C` with `C = 5493489663`; 21 entries (including `j = 0, 1` and the tail `j ≥ 233`) equal the exact floor within −1..0; 23 entries lie in between with no pattern (`verify_ln.py` prints the classes). Because the table is what the library uses, and because `LL[j]/16` shifts a draw by up to 3.4·10^8 units (larger than the distance between neighbouring `u` values near 2^15), a "mathematically correct" logarithm gives different placements: in the test of `tools/ln_check.py` 4,368 of 11,638 near-tie decisions differ.

**Therefore `LL` is shipped as data** (`data/ln_ll_table.json`, key `"LL"`, 256 integers). It is the only table-like constant in this specification. It was obtained from the read-only data of the official library (byte-identical in reef 18.2.8, squid 19.2.8 and tentacle 20.2.6), not typed from source; `PROVENANCE.md` explains the licensing position and the open decision for the project owner. `RH` and `LH` are *not* shipped: the formulas above reproduce the library's 258-word block exactly (`tools/verify_ln.py`: block found exactly once in each library).

An implementation must build `RH`/`LH` at start-up with at least 128-bit precision (e.g. `big.Float` with 192-bit mantissa, `ln 2` to 60 digits) or may precompute them; it must check `sha256` values in `vectors/intermediate/ln.json` (`sha256_RH`, `sha256_LH`, `sha256_LL`, `sha256_of_all_65536_values…`) in a unit test.

### 6.4 How the logarithm was checked **[verified]**

1. *Table values.* The 258-word `RH/LH` block built from the formulas above (using 90-digit decimal arithmetic) occurs exactly once, byte-for-byte, in the data of each library (`tools/verify_ln.py`). `data/ln_ll_table.json` occurs exactly once in each. That covers every table entry that can influence a result.
2. *Pipeline.* `tools/ln_check.py` builds a two-device straw2 bucket inside the official library and, for 1,346 inputs chosen so that every `LL[j]` (j = 0..255) and every `RH/LH[k]` (k = 0..128, including `k = 128`) is exercised at least 6 times, tunes the two weights until the predicted draws are within ±2 units, and compares the predicted winner with the library's winner: 11,638 decisions, 0 mismatches, for squid and tentacle (`vectors/intermediate/ln_check_results.json`). The same predictions with an exact floor logarithm disagree in 4,368 decisions, so the test is sensitive to every low-order effect.
3. *Whole placements.* All `crush/*.mappings.json` and `osdmaps/*` vectors (128,256 mappings in `crush/`, plus all PGs of `osdmaps/`, many through three-level straw2 trees) were reproduced (0 mismatches) by the author's private verification model, which was written from the behaviour in sections 5–14 but **not** re-derived from this text by a second person; the implementer's first run of those vectors is the real test of the prose.

### 6.5 Division and large weights

Weights are 32-bit raw values. The reference divides by the weight after converting it to a **signed 32-bit** integer. A weight `w ≥ 2^31` (= 32768.0 in dump units, only possible for aggregate bucket weights above 32 PiB at 1.0 per TiB) therefore becomes `w − 2^32 < 0`; the draw `trunc(L/w)` is then **positive** (≥ 0), so such an item beats every ordinary item. **[verified]** (`signed_weight_*` in `ln_check_results.json`, 240 decisions in `straw2_two_item_decisions.json`). An implementation must reproduce this; it should also log a warning.

## 7. Legacy bucket algorithms (`uniform`, `list`, `tree`, `straw`)

Refused in version 1 (R1). They are *not* specified. Facts needed to decide later: the JSON dump gives only `alg`, `hash`, item ids and weights; the internal values are derived from them by the builder. Observed placements for such maps are in `vectors/legacy/legacy_buckets.json` (all three releases agree) so that a later version has a test oracle. `crushtool --build` is the only way to create them without a cluster.

## 8. Rules

A rule is a list of steps. The interpreter keeps: a working list `W` (items), the result list `R`, and per-run copies of the tunables (section 9).

For one evaluation: `x` = placement seed, `result_max` = pool `size`, `rw` = reweight vector (section 11, one entry per OSD id `0..max_osd−1`), the active choose_args (section 12).

Initial values: `tries = choose_total_tries + 1`, `leaf_tries = 0`, `local_retries = choose_local_tries`, `local_fallback = choose_local_fallback_tries` (must be 0, R2), `vary_r = chooseleaf_vary_r`, `stable = chooseleaf_stable`; `osize = 0`.

| step (JSON `op`) | effect |
|---|---|
| `take` (`item`) | If `item` is a device with `0 ≤ id < max_devices`, or an existing bucket, `W := [item]`. Otherwise nothing happens (W keeps its old value). |
| `set_choose_tries n` | if `n > 0`: `tries := n` |
| `set_chooseleaf_tries n` | if `n > 0`: `leaf_tries := n` |
| `set_choose_local_tries n` (opcode 10, `{"opcode":10,"arg1":n}`) | if `n ≥ 0`: `local_retries := n` |
| `set_choose_local_fallback_tries n` (opcode 11) | if `n ≥ 0`: `local_fallback := n` (refuse if > 0) |
| `set_chooseleaf_vary_r n` (opcode 12) | if `n ≥ 0`: `vary_r := n` |
| `set_chooseleaf_stable n` (opcode 13) | if `n ≥ 0`: `stable := n` |
| `choose_firstn`, `chooseleaf_firstn`, `choose_indep`, `chooseleaf_indep` (`num`, `type`) | see below |
| `emit` | append the items of `W` in order to `R` while `|R| < result_max`; then `W := []` |
| `noop` (opcode 0) | nothing |

The set-steps change the values only for the rest of this evaluation; they do not modify the map. They may appear anywhere, but only affect later choose steps (all vectors use them first).

**Choose steps.** If `W` is empty the step does nothing. Otherwise, for each item `w` of `W` in order:
1. `n = num`; if `n ≤ 0` then `n += result_max` and if still `≤ 0` skip `w`.
2. Skip `w` unless it is an existing bucket id (devices and `NONE` are skipped silently, which makes `NONE` holes of a previous indep step vanish from later steps).
3. Resolve `type` (a type *name* in JSON) to its id.
4. *firstn variants*: run SELECT-ORDERED (section 9) with start bucket `w`, replica count `n`, target type, limit `result_max − osize`, `tries`, recursion tries `leaf_tries` if non-zero else `1` if `chooseleaf_descend_once` ≠ 0 else `tries`, and append what it returns to the new list; `osize += number returned`.
5. *indep variants*: `m = min(n, result_max − osize)`; run SELECT-POSITIONAL (section 10) with `m` slots, stride `n`, recursion tries `leaf_tries` if non-zero else `1`; append **all `m` slots** (holes included) to the new list; `osize += m`.
6. After all `w`: `W :=` the new list (the chosen items; for `chooseleaf` the chosen *leaf devices*).

The `x` passed to every selection is the seed. The result of the rule is `R` (at most `result_max` items, possibly fewer). A pool needs the first `size` items; hole entries `NONE` are only produced by indep steps.

**Verified rule shapes** (`vectors/crush/shelves36.mappings.json`): `take; chooseleaf firstn 0 type host|rack|shelf; emit`, `chooseleaf indep` likewise, `choose indep 3 type rack; chooseleaf indep 2 type host`, three-step `choose firstn 2 rack; choose firstn 2 host; chooseleaf firstn 1 shelf`, `choose … type osd`, two `take/emit` blocks (hybrid ssd+hdd), negative `num` (`chooseleaf firstn -1`), `take osd.3; emit`, with and without each `set_*` step.

## 9. SELECT-ORDERED (`firstn`; replicated pools)

Parameters: start bucket `B`; seed `x`; replica count `n`; target type `T`; the output list `out` that already holds `k` accepted items (`k = 0` for a fresh call; the call may be recursive for the leaf search, below); `limit` = how many more items may be added; `tries`; `rtries` (tries for the leaf recursion); `local_retries`; flags `leaf` (true for chooseleaf), `vary_r`, `stable`; `parent_r` (0 at top level).

It appends items to `out` and returns the new length.

For each **replica index** `i = i0, i0+1, …, n−1`, where `i0 = 0` if `stable` else `k` (the length of `out` when the call started); stop early when `limit` items were added:

* `F = 0` (failed attempts for this `i`, "total failures").
* **Descent**: `b = B`, `L = 0` (failures during this descent, "local failures"). Repeat **attempt** steps:
  1. `r = i + parent_r + F`.
  2. If `b` has no items: the attempt **fails** (go to step 7).
  3. Choose `item = straw2(b, x, r, p)` with `p = ` current length of `out`. (If `local_fallback > 0` a permutation choice replaces straw2; refused in v1.)
  4. If `item ≥ max_devices`: **abandon** `i` (add nothing, continue with `i+1`).
  5. `t` = type of `item`. If `t ≠ T`: if `item` is a device, or its bucket does not exist, **abandon** `i`; otherwise `b = item` and go to step 1 (a descent step; the counters `F`, `L` do **not** change, but `r` is recomputed identically).
  6. The attempt has now an item of the right type. `collide = item ∈ out[0..len)` (the items accepted so far; for the leaf recursion `out` is the list of leaf devices, so leaf collisions are checked among leaves). If not `collide`:
     * if `leaf`: if `item` is a device, the leaf is `item`; otherwise run SELECT-ORDERED recursively with start bucket `item`, replica count `n' = 1 if stable else len+1`, type 0, the leaf output list at its current length `len`, `limit' = limit remaining`, `tries' = rtries`, `rtries' = 0`, same `local_retries`, `leaf = false`, same `vary_r`/`stable`, `parent_r' = (r >> (vary_r − 1))` if `vary_r ≠ 0` else `0` (note: uses the *parent's* `r`, which includes `F`). The attempt **fails** if the recursion added no leaf.
     * if not failed and `t = 0`: the attempt **fails** if `is_out(item)` (section 11).
     If neither collided nor failed: **accept**: append `item` (and its leaf) at position `len`; continue with `i+1`.
  7. On `collide` or failure: `F += 1; L += 1`. Then, in this priority: if `collide` and `L ≤ local_retries`: next attempt **in the same bucket `b`** (step 1). Otherwise, if `local_fallback > 0 and L ≤ size(b) + local_fallback`: same-bucket retry (R2, not used). Otherwise, if `F < tries`: **restart the descent** (`b = B`, `L = 0`, step 1). Otherwise **abandon** `i`.

Notes **[verified]**: (a) `r` uses the replica index `i`, **not** the output length; after an abandoned `i` later replicas keep their `r`, so the result can be shorter than `n` and there is no "second pass". (b) With `chooseleaf_stable = 0` the leaf recursion's replica index is the current output length; with `1` it is 0, which keeps earlier choices stable when an OSD fails. (c) With `vary_r = 0` the leaf search is independent of the parent attempt; `vary_r = 1` uses `r`; `vary_r = 2` uses `r >> 1`, and so on. (d) `local_retries` applies only to collisions; rejections (is_out, failed leaf) restart the descent immediately unless `local_fallback`.

Values in the profiles: argonaut `choose_local_tries 2, fallback 5, total 19, descend_once 0, vary_r 0, stable 0`; bobtail `0,0,50,1,0,0`; firefly `0,0,50,1,1,0`; hammer = firefly (plus straw2 allowed); jewel (the default of every cluster created since 2016) `0,0,50,1,1,1`. **[verified]** all five profiles on a 48-OSD map (`vectors/crush/tun_*.mappings.json`; the argonaut run exercises the permutation fallback, which version 1 refuses).

## 10. SELECT-POSITIONAL (`indep`; erasure-coded pools)

Parameters: start bucket `B`; `x`; `m` slots; stride `n`; type `T`; `tries`; `rtries`; `leaf`; `parent_r`; the base slot index `s0` (0 at top level; the slot index of the parent in the recursion); position `p`.

State: `slot[0..m−1] = UNDEF`; `leafslot[0..m−1] = UNDEF`; `left = m`; `F = 0`.

While `left > 0` and `F < tries`: for each slot `i = 0..m−1` that is still UNDEF (in index order) do an attempt:
1. `b = B`. Loop: `r = s0 + i + parent_r + n·F`.
2. If `b` has no items: nothing is decided (the slot stays UNDEF; it will be retried in the next round). Stop the attempt.
3. `item = straw2(b, x, r, p)`.
4. If `item ≥ max_devices`: `slot[i] = leafslot[i] = NONE`, `left −= 1`; stop.
5. `t = type(item)`. If `t ≠ T`: if `item` is a device or its bucket does not exist: `slot[i] = leafslot[i] = NONE`, `left −= 1`; stop. Otherwise `b = item`, go to 1 (`r` is recomputed with the same `F`, hence the same value).
6. If `item` equals any value of `slot[0..m−1]`: collision, slot stays UNDEF; stop.
7. If `leaf`: if `item` is a device: `leafslot[i] = item`. Otherwise run SELECT-POSITIONAL recursively with start bucket `item`, `m' = 1`, same `n`, type 0, `tries' = rtries`, `rtries' = 0`, `leaf = false`, `parent_r' = r`, `s0' = s0 + i`, `p' = s0 + i`, writing into `leafslot[i]`. If the recursion ends with `NONE`: slot stays UNDEF; stop. (Leaves chosen for different slots are **not** compared with each other.)
8. If `t = 0` and `is_out(item)`: slot stays UNDEF; stop.
9. `slot[i] = item`, `left −= 1`; stop.

After each full pass `F += 1`. At the end every slot still UNDEF becomes `NONE`; every UNDEF `leafslot` becomes `NONE`. The output is `slot` (or `leafslot` for chooseleaf). Because every slot has its own `r = i + n·F + …`, the position of an OSD in the result does not depend on the failure of other positions. **[verified]** 3 EC rule shapes × 3 maps × 2 weight states.

Note the `p` (choose_args position): top level passes 0 for every slot; the leaf recursion passes the slot index.

## 11. Reweight and `is_out`

The reweight vector `rw[o]` is the OSD's `weight` of the OSDMap (16.16, `0x10000` = in, `0` = out, fractions = partially out). It is **independent of the CRUSH weight**.

`is_out(item = o, x)`:
* `true` if `o ≥ len(rw)` (OSD id beyond `max_osd`);
* `false` if `rw[o] ≥ 0x10000`;
* `true` if `rw[o] = 0`;
* otherwise `true` iff `(H2(x, o) & 0xffff) ≥ rw[o]`.

It is evaluated only for items of type 0, after the collision check, on the final device. A device that is *down* is still "in" here; down OSDs are removed after CRUSH (14.3). **[verified]**

## 12. Weight sets and `choose_args` (balancer crush-compat, per-pool weight sets)

A *choose_args set* has an integer key and, for some buckets, an optional `weight_set` (a list of positions, each a list of one raw weight per bucket item) and an optional `ids` list (one id per bucket item).

Selecting the set for a pool: the set with key = pool id if it exists, else the set with key `−1` (default), else none. **[verified]** (osdmaps `shelves_args`: pool 1 has its own set, pool 6 uses the default). `crushtool --test` always uses key 0, falling back to −1.

For bucket `b` with an entry in the active set: if it has a `weight_set` with `P` positions, the weights for a draw at position `p` are those of position `min(p, P−1)` (the last position repeats); if it has `ids`, the hash sees `ids[i]` instead of the item id. A bucket with no entry, or with neither list, behaves normally. The `position` `p` is defined in sections 9 and 10: for ordered selection the number of items already accepted by this call; for positional selection 0 at the top level and the slot index in the leaf recursion. **[verified]** with 1- and 3-position sets and `ids`, rules firstn, indep, two-step.

Shadow buckets get weight sets only if the set existed when the shadow tree was last rebuilt; their `ids` are never copied (so a shadow bucket hashes real ids even if its original uses `ids`). The dump shows exactly what applies; the engine just uses the dump.

## 13. Device classes and shadow trees

For every class `c` and every root-or-inner bucket `B` of the original tree, Ceph keeps a *shadow* bucket named `B~c` containing, in the same order and with the same algorithm, hash and type, (a) the devices of class `c` with their original weights, and (b) the shadow bucket of every child bucket (even an empty one), with weight = the sum of that shadow's items. A rule `take root class c` stores the id of `root~c`. The dump contains all shadow buckets; they must be used as they are (ids are part of the hash). An engine that wants to *validate* a dump can rebuild the shadow content (ordering, weights) but not the ids. **[verified]** shadow trees consumed straight from the dump reproduce rules 5, 6, 10 of `shelves36` (class ssd, hybrid, nvme).

## 14. From CRUSH output to up/acting (OSDMap level)

Inputs per PG `(pool, ps)`: pool record, OSD records, tables `pg_upmap`, `pg_upmap_items`, `pg_upmap_primaries`, `pg_temp`, `primary_temp`, `primary_affinity`. Let `shift = (pool type = replicated)`. `exists(o)`: `0 ≤ o < max_osd` and the OSD is listed in `osds`. `down(o)`: not `up`.

### 14.1 Raw
`raw = rule(x)` with `result_max = pool.size` (empty if `crush_rule < 0`). Then remove non-existent OSDs: replicated pools delete them (list closes up), erasure pools replace them with `NONE`. `raw_primary` = first non-`NONE` entry of `raw` (or `−1`).

### 14.2 Upmap (applied to `raw`, producing the list used for `up`)
Let `pg = (pool, stable_mod(ps, pg_num, mask))` (equals `ps` for valid PGs).
1. If `pg_upmap[pg]` exists: if **any** OSD `t` in it satisfies `0 ≤ t < max_osd and rw[t] = 0` (a target marked out), the whole entry is ignored **and the processing of this PG's upmap tables stops here (items and primaries are not applied either)**. Otherwise `raw := pg_upmap[pg]` (any length; `NONE` allowed).
2. If `pg_upmap_items[pg]` exists, apply its pairs `(from, to)` **in order**, each against the current list: if `to` is already in the list, skip the pair; else find the first position holding `from` such that `to` is not an out OSD (`to ≠ NONE and 0 ≤ to < max_osd and rw[to] = 0` makes a pair ineffective); if found, replace it by `to`. `from = NONE` replaces a hole; `to = NONE` creates one. A pair set `[(a,b),(b,a)]` therefore changes nothing (both pairs find their target present).
3. If `pg_upmap_primaries[pg] = q` exists and `q ≠ NONE`, `0 ≤ q < max_osd`, `rw[q] ≠ 0`: if `q` occurs in the list at some index `> 0`, swap it with index 0 (index 0 itself is never "found": `q` already first is a no-op).
**[verified]** 25 crafted cases plus balancer-generated items (`osdmaps/shelves_overrides`, `shelves_balanced`).

Upmaps are looked up by the *reduced* pg, so a table key with `ps ≥ pg_num` is never used.

### 14.3 Up
Replicated: drop every OSD that does not exist or is down (list closes up). Erasure: replace each such OSD by `NONE`. `up_primary` = first non-`NONE` entry (or `−1`).

### 14.4 Primary affinity
`pa[o]` is the OSD's primary affinity (16.16, default `0x10000`). If every non-`NONE` OSD of `up` has `pa = 0x10000` nothing changes. Otherwise scan `up` in order, skipping `NONE`: an OSD `o` is **accepted** as primary if `pa[o] = 0x10000`, or if `(H2(x, o) >> 16) < pa[o]`; the first accepted OSD is the primary. If none is accepted, the first non-`NONE` OSD of `up` that was rejected is the primary (it "falls back"). If the result is a replicated pool and the primary is not at index 0, it is moved to the front (the others keep their order); for erasure pools the order never changes. **[verified]**

### 14.5 Temp mappings and acting
`pg_temp[pg]`: every listed OSD that does not exist or is down is dropped (replicated) or replaced by `NONE` (erasure). `acting` = that list if the table has an entry *and the resulting list is non-empty*; otherwise `acting = up`. `acting_primary`: `primary_temp[pg]` if present (taken as is, no existence/up check); else the first non-`NONE` OSD of the temp list if a non-empty temp list was used; else `up_primary`. Entries are looked up by the reduced pg. Notes **[verified]**: a `pg_temp` whose members are all down yields an empty list, hence `acting = up`; `primary_temp` can name an OSD that is not in `acting`.

### 14.6 Order summary
`raw` is computed once; upmap changes the list before down-filtering; primary affinity sees only `up`; temp never changes `up`.

## 15. Holes in erasure-coded sets

Erasure pools keep positions: position `i` is shard `i`. `raw`, `up`, `acting` have exactly `size` entries (indep produces `m` slots; upmap with a shorter `pg_upmap` can produce fewer, which is passed through). `NONE` (2147483647 in JSON/CLI output, `0x7fffffff`) is a hole: CRUSH could not find an OSD (too few failure domains or too many OSDs out), the OSD does not exist, is down, or was replaced by upmap/pg_temp. A hole never shifts later entries. Whether a PG has enough shards for `min_size` is a pool-health concern and is not computed here.

## 16. Tunables (summary of effect)

| tunable | effect | v1 |
|---|---|---|
| `choose_total_tries` (default 50) | `tries = value + 1` descents per replica (firstn) / rounds (indep) | supported |
| `choose_local_tries` (0 since bobtail) | same-bucket retries after a collision | supported |
| `choose_local_fallback_tries` (0 since bobtail) | exhaustive permutation search | **refused if ≠ 0** |
| `chooseleaf_descend_once` (1) | leaf recursion gets 1 try instead of `tries` | supported |
| `chooseleaf_vary_r` (1) | leaf recursion's `r` derived from the parent's `r` (`>> (v−1)`) | supported |
| `chooseleaf_stable` (1) | leaf recursion uses replica index 0 (firstn) | supported |
| `straw_calc_version`, `allowed_bucket_algs`, `msr_*` | do not influence straw2 placements | read, ignored (msr: R3) |

## 17. What this specification does not define exactly

See `README.md` "Open points". The most important: (1) legal status of the 256-number `LL` data; (2) namespace/locator hashing is source-derived; (3) the weights of non-existent OSDs come only from `osd tree`; (4) float32 weight sets; (5) behaviour on malformed maps; (6) releases other than 18.2.8, 19.2.8, 20.2.6 were not run.
