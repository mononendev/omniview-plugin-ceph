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

## 18. Upmap cleanup at epoch change (monitor behaviour)

Status: Reef 18.2.8, Squid 19.2.8, Tentacle 20.2.6; behaviour read from the sources and exercised with the official `osdmaptool` (79 cases, `testdata/vectors/upmap_cleanup/`). Marked **[verified]** = reproduced by a vector; **[source-only]** = derived by reading, no vector.

### 18.1 When it runs and what it looks at

* The cleanup runs **every time the monitor builds a new OSD map epoch**, whatever the reason (an OSD marked out/in/down, a reweight, a primary-affinity change, a CRUSH map replaced or edited, a pool created, deleted or changed, a new upmap command, …). There is no list of triggering events and no attempt to restrict the work to "affected" PGs: **every PG that has an entry in `pg_upmap`, `pg_upmap_items` or `pg_upmap_primaries`, in every pool, is re-validated at every epoch**.
* It evaluates the map **as it will be after the epoch's own change** (the map after the pending change was applied, including upmap entries added in the same epoch; entries that fail are also withdrawn from the pending change). Its removals and rewrites become part of the same epoch, so the published map never carries an entry that fails the checks below against its own CRUSH map and OSD weights. For a client holding only the published maps: *the map after the change is already clean*; the "before cleanup" map exists only inside the monitor. The vectors name it `after_change`.
* The PGs are checked independently of each other. The only internal tunable is the chunking of the work (an inline pass when fewer than 512 PGs have entries, otherwise parallel chunks of 256 PGs; a developer-level monitor option). It does not change the result. **[source-only]**
* Cleaning of `pg_temp` and `primary_temp` happens in the same step but is a different procedure and is not described here. When a pool is **deleted**, all three tables lose the pool's entries immediately (all releases, including `pg_upmap_primaries`, and entries still pending in the same epoch). **[source-only]**
* Running the cleanup twice is a no-op. **[verified]** (second pass after each of the 79 cases printed nothing.)

### 18.2 Quantities

For a PG `pg` of pool `P` let:

* `raw` — the CRUSH result of section 14.1: the rule evaluated with the current OSD weights and `pool.size`, non-existent OSDs removed (replicated) or `NONE` (erasure). **No upmap applied.**
* `applied` — `raw` with the three upmap tables applied exactly as in section 14.2 (so a `pg_upmap` list or an item pair whose target is out is *not* applied; see 14.2). Down OSDs are still in it, `NONE` holes are still in it.
* `size`, `rule` — the pool's current size and crush rule; `max_osd`; `rw[o]` — reweight of OSD `o` (16.16).

### 18.3 The checks, in order, per PG

"**Whole PG**" means: the PG's entries in `pg_upmap`, `pg_upmap_items` **and** `pg_upmap_primaries` are all removed (Reef: only the first two, see 18.8). Checks 1–6 always remove the whole PG; 7 may remove it or rewrite the entry; 8 and 9 remove only primaries. The first check that removes the whole PG ends the examination of that PG.

| # | Check | Outcome when it fails |
|---|---|---|
| 1 | The pool exists and `ps < pg_num_pending` (the pool's pending PG count; equals `pg_num` unless a merge is in progress) | whole PG; additionally the pool is marked for the pool-wide primary reset of step 9 |
| 2 | The PG is not the **merge target** of a pending merge: with `pg_num_pending < pg_num`, a PG `t < pg_num_pending` is a target when some `ps` in `[pg_num_pending, pg_num)` has `t` as its parent (parent = `ps` with its highest set bit cleared; for `pg_num` 32 and pending 24 the targets are 8…15). The merge sources themselves are already caught by check 1 | whole PG; pool marked as in step 9 **[verified]** (`hand_30`; check 1 with a pending merge: `hand_18`) |
| 3 | The pool's crush rule exists | whole PG (the pool cannot be mapped) **[verified]** `hand_19` |
| 4 | Structure check of `applied` against the rule (18.4) | whole PG |
| 5 | Weight check of every OSD in `applied` (18.5) | whole PG |
| 6 | `pg_upmap` only: if the list is identical to `raw` (same order, same length) the entry is redundant; if its length differs from the pool's **current** size it is stale. The identical-to-raw test is made first | whole PG |
| 7 | `pg_upmap_items`: pairs are examined **in order**; a pair is dropped if its source OSD is not in `raw`, or if its target is a real OSD id (`0 ≤ t < max_osd`) with `rw[t] = 0`. Targets that are `NONE`, negative or `≥ max_osd` are never "out". Pairs are **not** dropped for: target already in `raw`, swap pairs, duplicate pairs, target down, target not existing, source = target | no pair left: whole PG. Some pairs dropped: the entry is **rewritten** with the surviving pairs in the original order (only `pg_upmap_items` changes). None dropped: untouched |
| 8 | `pg_upmap_primaries`: the entry is valid only if the named OSD is a member of `raw` at an index **≥ 1** (the position in the plain CRUSH list, not in `applied`). Equal to `raw[0]`, absent from `raw`, or introduced by an item pair (not in `raw`) are all invalid. No pool-type or existence check | **only the primary entry** of that PG is removed (Squid, Tentacle) |
| 9 | Pool-wide primary reset: if check 1 or 2 fired for any PG of a pool (a pool that is gone, shrunk or merging) | **all** `pg_upmap_primaries` entries of that pool are removed, valid or not, including entries still pending (Squid, Tentacle) |

**[verified]** for 1–9 by the hand cases `hand_01` … `hand_30` and the 49 cluster cases. Details that the vectors show and that are easy to get wrong:

* The pair test and the primary test look at `raw`, **not** at `applied`: after a `pg_upmap` list replaced the CRUSH result, an items pair whose source is only in the list but not in `raw` is dropped; a primary that was made possible only by an item pair is removed (`hand_14`, entry `1.14`). (In `hand_28` a `pg_upmap` list and an items pair coexist; the pair's source happens to be in `raw` too, so both are kept.)
* A `pg_upmap` whose list contains an OSD with reweight 0 is **kept**: the application of 14.2 ignores such a list, so `applied = raw`, and nothing in 6 or 5 fails. The entry stays in the map and has no effect (`hand_13`).
* Pairs that change nothing are kept when they pass the two pair tests: target already in `raw`, `[(a,b),(b,a)]` (`hand_29`).
* A down OSD, a partially-out OSD (reweight strictly between 0 and 1), or an OSD that does not exist but is still in the CRUSH tree with non-zero reweight never causes removal (`hand_12`, `hand_26`).
* Whole-PG removal also removes a perfectly valid primary entry of the same PG (`hand_15`, Squid/Tentacle).
* After a pool's `pg_num` was lowered (or a merge is pending) a valid primary entry of a PG below the new count is removed too (`hand_16`, `hand_18`: `1.5`, `1.1d`).
* After `pg_num` was *raised* nothing is removed (`hand_17`).

### 18.4 Structure check of `applied` against the rule (check 4)

The check needs only the rule's steps; it does not re-run CRUSH. It walks the steps once:

* Every `take` sets the current root (the last `take` seen before an `emit` counts; a root that is a device id makes the subtree test of that block vacuous).
* For a `chooseleaf` step (firstn or indep) with count `n` and type `T`: `n ≤ 0` means `n + pool size`; the pair `(T, n)` is recorded for the current block (the first record per type wins; the pair is recorded for the device type too). If `T` is not the device type, **every OSD of `applied`** is mapped to its ancestor of type `T`: the search starts at each `take` root of the **whole rule** (all `take` steps, shadow roots included) and finds the bucket of type `T` that contains the OSD. OSDs with no such ancestor (including `NONE`) are skipped silently. If two or more OSDs share an ancestor, the check fails — failure-domain violation. For `T` = device type nothing is checked, so a rule that chooses leaves of type `osd` never fails here (`hand_22`). **Repeated OSDs count once**: the OSDs under each ancestor are collected as a set, so a list in which the same OSD occurs twice (a rule such as `take rack A; chooseleaf firstn 1 type host; emit; take root; chooseleaf firstn -1 type host; emit` can pick the same OSD in both blocks) passes as long as no *different* OSD shares that host (`hand_dup_01`: entry `5.4` keeps `[2,2,0]`; entry `5.6`, which adds a second OSD on the repeated OSD's host, is removed); the take-subtree test of the `emit` step, in contrast, is positional and examines every list element.
* For a `choose` step (firstn or indep) with count `n` and type `T` not the device type: the number of distinct ancestors of type `T` over all OSDs in `applied` must not exceed `n` (with `n ≤ 0` replaced by `n + pool size`), otherwise failure. The pair `(T, n)` is recorded as above. **[verified]** `hand_08` (a replica moved into a third rack of a "2 racks" rule).
* At each `emit`: the expected number of OSDs of the block is the product of the recorded counts (an empty product is 1); the next that many OSDs of `applied` (a cursor that **continues across emits**, in list order) must all lie in the subtree of the block's root; a shadow (device-class) root contains only the OSDs of that class, so an OSD of another class fails (`hand_24`). Then the block state is cleared.
* Other steps (set-steps, noop) are ignored.

Consequences: with several `take`/`emit` blocks (`hand_23`, racks 0 and 1): the first OSD(s) must be under the first root, the next under the second; an OSD from a third rack fails; replacing within the same root passes if the domain rule holds. With indep rules the list positions are shard positions; the check is positional in exactly the same way. The failure-domain test ignores which block an OSD belongs to: all OSDs of `applied` are compared against every `chooseleaf` type of the rule.

### 18.5 Weight check of every OSD in `applied` (check 5)

For every `take` of the rule the engine builds a table `OSD → normalised CRUSH weight`: a device take gives that device weight 1; a bucket take gives every device found at any depth below it, with the weight stored for it in the item list of its **own parent bucket in that tree** (the shadow bucket's number for a class root). Only the zero test below matters, so the normalisation (division by the sum of the weights) can be ignored; an OSD reachable through several takes has one entry (one of the stored weights; this only matters if some are zero).

Each OSD of `applied` must then satisfy:

1. it is in the table — otherwise failure ("gone or moved out of the rule's tree"): this covers an OSD removed from the CRUSH tree, an OSD outside the rule's root or class, an OSD id that is not in CRUSH at all, **and `NONE`** (a hole of an erasure pool's raw set, or a pair with target `NONE`, makes the **whole PG** fail) — **[verified]** `hand_20`, `hand_27`, `hand_11`, `hand_24`, `hand_25`;
2. `rw[o]/65536 × normalised weight ≠ 0` — failure if the reweight is 0 (out) or the CRUSH weight in the parent bucket is 0 — **[verified]** `hand_09`, and the `out`, `crush_weight` clusters. A partial reweight passes.

Not checked: whether the OSD exists in the OSD map, whether it is up, class membership other than through the shadow root of a class `take`. An OSD whose id is `≥ max_osd` **and** present in the CRUSH tree makes the monitor abort ("assertion", reading its reweight); treat as undefined, refuse to compute. **[source-only]**

### 18.6 Erasure-coded pools, `NONE`, holes

* Erasure pools are cleaned by the same checks (items, `pg_upmap`; the `ceph osd pg-upmap-primary` command refuses erasure pools, but the cleanup has no pool-type test).
* **Any `NONE` in `applied` removes the whole PG** (check 5, point 1): raw holes caused by OSDs out or too few failure domains, an item pair with target `NONE`, a `pg_upmap` list containing `NONE`. After OSDs 0–5 were marked out in `hand_27` both EC entries disappeared; their raw sets had holes.
* An item pair with source `NONE` only matches a hole in `raw` (check 7); with no hole in `raw` it is dropped like any pair with an absent source (`hand_20`: `2.3`).
* A pool size change of an erasure pool cannot be made by the command; a `pg_upmap` of the wrong length is removed (`hand_21`).

### 18.7 Which pool/OSD/CRUSH events remove what (derived from the table)

| change | typical effect on entries |
|---|---|
| OSD marked out (`rw = 0`) | pairs targeting it dropped (partial entries rewritten, check 7); entries whose `applied` still contains it can only arise through `pg_upmap` (kept if the application ignored it, else removed by 5.2); `raw` changes, so pairs whose source left `raw` are dropped; primaries no longer in `raw[1:]` removed |
| OSD marked in (including restored old weight) | `raw` now contains the OSD: pairs whose source is no longer in `raw` and primaries that changed index are removed/dropped; entries stay otherwise |
| OSD down | nothing (down is not examined); acting/up are affected, not the tables |
| partial reweight | nothing unless it changes `raw` |
| CRUSH map replaced/edited, CRUSH weight 0, bucket moved | checks 4 and 5 against the new tree: duplicates in a failure domain, OSD outside the root/class or gone, weight zero → whole PG; changed `raw` → check 7/8 |
| pool rule changed | checks 3–5 against the new rule (class roots, failure domains) and new `raw` |
| pool size changed (replicated; `min_size` follows, 18.10) | `pg_upmap` lists of the old length removed; `raw` changes with the size, so pairs/primaries (index ≥ 1 in the shorter or longer `raw`) are re-judged. **[verified]** `pool_size_*` |
| `pg_num` lowered / merge pending | PGs above the count and merge parents: whole PG; Squid+: all primaries of the pool |
| `pg_num` raised | nothing |
| pool deleted | everything of that pool (at deletion) |

Statistics of the 49 cluster vectors (7 each of out, in, crush replacement, pool rule, pool size, crush weight, bucket move; 20 of them with official `--read` primaries): the cleanup printed 746 `rm-pg-upmap-items` commands (whole items entries removed), 62 `pg-upmap-items` commands (entries rewritten with fewer pairs) and 156 `rm-pg-upmap-primary` commands; `pool_size_42_1` removes nothing (a size increase that leaves every entry valid).

### 18.8 Differences between the releases

* **Squid 19.2.8 = Tentacle 20.2.6**: identical cleanup code and identical command lists for all 79 cases. **[verified]**
* **Reef 18.2.8** has no cleanup for `pg_upmap_primaries` at all: no check 8, no step 9, and a whole-PG removal leaves the primary entry behind. Items/`pg_upmap` handling (checks 1–7) is identical. A pool deletion still removes the pool's primaries. **[verified]** 24 cases (`reef_differs`: 20 cluster cases, 4 hand cases), e.g. `hand_14`, `hand_15`, `hand_16`, `hand_18`.
* Mapping results of the `before` and `after_change` maps (including tables with primaries) are identical in all three releases. **[verified]**

### 18.9 `osdmaptool --upmap-cleanup` versus the monitor

The tool runs the same validation code on the map file it is given and prints the commands (`ceph osd rm-pg-upmap-items …`, `ceph osd pg-upmap-items …` for rewrites, `ceph osd rm-pg-upmap-primary …`). It does **not** cover:

* the change itself — it validates the map as loaded; to get the monitor's view the change must first be applied: `--mark-out` and `--adjust-crush-weight` are applied before the cleanup in the same run, `--import-crush` is applied **after** it (a replaced CRUSH map needs a separate run or an edited file); the tool also knows nothing about entries pending in the monitor in the same epoch;
* the removal of a deleted pool's entries (that happens in the pool-removal command, section 18.1);
* `pg_temp`/`primary_temp` cleaning;
* persistence: used alone it prints commands and does not rewrite the map file **[source-only]**; the vectors apply the printed commands themselves;
* Reef: like the monitor, no primary cleanup.

`--upmap` (the balancer) runs the same cleanup first. The vectors apply the printed commands to the changed map to obtain `after_cleanup`; applying them reproduces exactly the tables of the monitor's new epoch. **[verified]** only in the sense that the same function is used; no monitor was run.

### 18.10 `ceph osd out`, `ceph osd in` and the saved weight; value conversions; `osd pool set size`

* **Saved weight.** `osd dump` has, per OSD, an `osd_xinfo` object with `old_weight` (unsigned 16.16, `0` = nothing saved). Rules: (a) `osd out`: if the OSD is not already out, weight := 0; the **current** weight (if non-zero) is stored in `old_weight`, overwriting any earlier value. (b) The monitor's automatic down→out (after `mon_osd_down_out_interval`, or destroyed OSDs): weight := 0, the AUTOOUT state bit is set, `old_weight` := the weight at that time. (c) `osd in`: if the OSD is already in (exists and weight ≠ 0) nothing happens (a partial reweight stays); otherwise weight := `old_weight` if it is greater than 0 and `old_weight` := 0; if `old_weight` is 0 the weight becomes `0x10000` (1.0). (d) When an OSD boots and the monitor marks it in automatically (the options for auto-out OSDs, new OSDs, or "always"): same restore rule as (c). (e) Any incremental that sets a non-zero weight (including `osd reweight`, `osd in`) clears the AUTOOUT and NEW bits and resets `old_weight` to 0 in the resulting map; `osd reweight 0` sets weight 0 **without** saving anything, so a later `osd in` gives 1.0. (f) Destroying/purging an OSD clears its record. Consequence for the engine: a "mark in" prediction is `old_weight` when `> 0`, else 1.0; the vectors `in_*` restore 1.0 (even variants) or 0.5 (odd variants). **[source-only]** for (b), (d), (f); (a), (c), (e) read in the command code, not run (no monitor).
* **Floating-point conversions** (truncation, never rounding): `osd reweight w` → `weight = (int)(w × 65536)` computed in 64-bit float; `osd primary-affinity w` → `(int)(w × 65536)` likewise; `osd crush reweight` / `crushtool --reweight-item` → `(int)(w × 65536)` computed in **32-bit** float. The dumps print the resulting 16.16 value as a 32-bit float of `raw/65536`; the loader must decode with `round(v × 65536)`, never truncation (a printed `0.8999939` is raw 58982). **[source-only]**; decoding **[verified]** by every vector.
* **`osd pool set size N`**: refused for erasure pools; for replicated pools `min_size` is **reset** to the default for N — the option `osd_pool_default_min_size` capped at N, or if that option is 0 (the default) `N − ⌊N/2⌋` (size 2 → 1, 3 → 2, 4 → 2). The cleanup vectors apply the same rule. **[source-only]**; the resulting maps were built to match.

### 18.11 Effects of CRUSH edits on the weights stored in the map

From `crush_edit_effects.json` (one cluster with device classes and two-position weight sets; `crushtool --reweight-item` and `--move`, the same `CrushWrapper` operations that the monitor's `ceph osd crush reweight` (equivalence read from source, weight-set update enabled by the default option) and `ceph osd crush move` call; identical output from Reef, Squid and Tentacle). **[verified]**

* **Reweight of a device.** The stored weight of the device changes in **every bucket that lists it — original and shadow buckets**. Each ancestor's entry for its child is then set to the **child's new total** (the stored sum), not to "old + delta"; with consistent sums this equals the old value plus the same delta (e.g. device 2.0 → 0.5: host 3.0 → 1.5, rack entry for the host 3.0 → 1.5, root entry for the rack 10.5 → 9.0 in the weight set). Ancestors above, original and shadow trees alike, are updated.
* **Weight sets (`choose_args`) on reweight.** The device's entry is set to the new weight **in every position** of the weight set (not scaled); the ancestors' entries are adjusted, per position, by the change of the child's weight-set sum in that position. Shadow buckets that had no weight-set entry before the edit have one afterwards (created while the shadow tree is rebuilt). Never derive weight sets yourself: use the dump.
* **Move of a bucket** (`crush move`): the bucket is **appended as the last item** of the new parent (not sorted); in the old parent the remaining items keep their order. Weights of both parents and all their ancestors (original and shadow) are recomputed from the new totals. Shadow bucket **ids are unchanged** (all 34 shadow ids identical before and after), the moved bucket's shadow bucket is appended to the new parent's shadow bucket. Weight-set rows of the parents lose/gain one column; the weight sets of rebuilt shadow buckets may contain zeros in a position (the vector shows `0` values in position 0 of `rack0~ssd` after the move) — another reason not to derive them.
* **Not verified**: `crush link`/`unlink`/`set`, adding a device, the monitor's own re-encoding after the edit, bucket types other than straw2.

### 18.12 Vectors, regeneration and provenance of this section

Files: `testdata/vectors/upmap_cleanup/index.json` (format description, tool versions, sha256 of the three `crushtool`, `osdmaptool`, `libceph-common.so.2`), `clusters/<kind>/<id>.json` (49, plus 4 `clusters/dup/` cases with the repeated-OSD rule), `hand/<id>.json` (33, `hand_dup_01..03` are the repeated-OSD cases; in them the pairs that replace a copy of the repeated OSD move the first list element out of rack A and are removed by the take-subtree test), `crush_edit_effects.json`. Total 2.2 MB.

Clusters: 12–36 OSDs (3–4 racks × 2–3 hosts × 2–3 OSDs, weights 0.5–4.0, every third with `ssd`/`hdd` classes), pools: replicated 3 on hosts (128 PGs), erasure size 4 on hosts (64), replicated 2 on racks (64), plus replicated 2 on class ssd where classes exist. Upmaps by `osdmaptool --upmap … --upmap-max 40 --upmap-deviation 1` (the official balancer, Tentacle), primaries (clusters with `variant % 3 = 0`) by `osdmaptool --read … --read-pool rep_host`. Change kinds: out, in (balancer ran with the OSD out; then in with weight 1.0 or 0.5), crush replacement (OSD removed from the tree; one host's OSDs at weight 0; host moved to another rack — all re-compiled with `crushtool -c`), pool rule, pool size (3→2, 3→4), crush weight (`crushtool --reweight-item` to 0, 0, 0.25), bucket move (`crushtool --move`). Each case: `before`, `after_change`, `cleanup_commands` printed by `osdmaptool --upmap-cleanup`, `after_cleanup` (commands applied), explicit rows of the affected PGs and the sha256 of all PGs per pool. The cleanup and the mappings were run on all three releases: mappings equal, Squid = Tentacle commands, Reef differences recorded.

Validation with the existing Go engine (outside this document): loading `before` and `after_change` of every case and comparing the pool hashes matched for 512 of 513 pool states (checked before the repeated-OSD cases were added); the exception is `hand_19` (pool with missing crush rule: the engine refuses it, which section 1 R6 requires).

Regeneration: `docs/placement/tools/gen_upmap_cleanup.py <outdir> --part all` after `docs/placement/tools/fetch_ceph.sh` (official packages below `/tmp/ceph`, nothing installed; package sha256 in `docs/placement/tools/PACKAGES.sha256`). The fixture editor `osdmap_edit.py` re-encodes the client part of the OSD map (round trip verified); it was extended with the pool fields `pg_num_target`, `pgp_num_target`, `pg_num_pending` (offsets found by experiment). The earlier fixtures of this repository left those three fields stale (default map values) — they do not matter for mapping, but section 18 reads `pg_num_pending`.

Provenance for this section (clean-room): read for understanding, from tags `v18.2.8`, `v19.2.8`, `v20.2.6` of `ceph/ceph` (LGPL-2.1 or LGPL-3; nothing copied, no code or identifiers reproduced): `src/osd/OSDMap.cc/.h` (upmap validation, apply, incremental application, `osd_xinfo`), `src/mon/OSDMonitor.cc/.h` (when the validation runs, pool removal, `osd out/in/reweight/primary-affinity`, `osd pool set size`, crush reweight), `src/crush/CrushWrapper.cc/.h` (rule-structure verification, per-rule weight table, reweight/move operations), `src/tools/osdmaptool.cc`, `src/tools/crushtool.cc`, `src/osd/osd_types.cc` (merge test), `src/common/options/global.yaml.in` and `config.h` (min_size default). The source files were deleted from `/tmp` after use. The official binaries (same packages as sections 1–17) were executed only.

**Not defined exactly / not verified:** the monitor was never run (all monitor behaviour is read from source: 18.1, 18.10); `NaN` behaviour when a rule's takes have total CRUSH weight 0; the abort for OSD ids at or above `max_osd`; pool-deleted primaries removal in the cleanup (only the explicit removal at deletion is read); release point versions other than the three listed; maps with `choose_args` (not exercised by the cleanup vectors); EC pools with the Tentacle optimisation flag; legacy bucket algorithms.
