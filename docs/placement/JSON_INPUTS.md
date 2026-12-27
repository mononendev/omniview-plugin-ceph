# JSON inputs of the placement engine

Samples of every document are in `vectors/osdmaps/<scenario>.{crush_dump,osd_dump,osd_tree}.json` (tentacle) and `shelves_states.osd_dump.{reef,squid}.json`. They were produced by `crushtool -i <map> --dump -f json`, `osdmaptool --dump json <osdmap>` and `osdmaptool --tree=json <osdmap>`. These are the same code paths as `ceph osd crush dump`, `ceph osd dump -f json` and `ceph osd tree -f json` (the mon commands call the same dump functions; not run against a cluster).

## 1. `osd crush dump` (required)

| field | use |
|---|---|
| `devices[]` `{id,name,class?}` | `max_devices = len(devices)`; `class` informative |
| `types[]` `{type_id,name}` | map step `type` names to ids (type 0 is the device type; its name is `osd` or `device`) |
| `buckets[]` `{id,name,type_id,alg,hash,weight,items[]}` | `items[]` = `{id,weight,pos}` in item order (array order = `pos`). Include shadow buckets (`name` contains `~`). `weight` (bucket total) is informational. `alg` must be `straw2` (R1), `hash` `rjenkins1` (R4) |
| `rules[]` `{rule_id,rule_name,type,steps[]}` | `type` 1 replicated, 3 erasure (4/5 MSR: R3). Steps: `{op:"take",item,item_name}`, `{op:"emit"}`, `{op:"noop"}`, `{op:"choose_firstn"/"choose_indep"/"chooseleaf_firstn"/"chooseleaf_indep",num,type:<type name>}`, `{op:"set_choose_tries"/"set_chooseleaf_tries",num}`. **Quirk:** `set_choose_local_tries`, `set_choose_local_fallback_tries`, `set_chooseleaf_vary_r`, `set_chooseleaf_stable` appear as `{"opcode":10..13,"arg1":n,"arg2":0}` (no `op`) in all three releases. Squid+: `choosemsr`, `set_msr_descents`, `set_msr_collision_tries` |
| `tunables` | `choose_local_tries`, `choose_local_fallback_tries`, `choose_total_tries`, `chooseleaf_descend_once`, `chooseleaf_vary_r`, `chooseleaf_stable` (integers). Other keys ignored |
| `choose_args` | object; key = string integer (`"-1"` default set, otherwise pool id); value = list of `{bucket_id, weight_set?:[[float…]…], ids?:[int…]}`; always present in the dump (may be `{}`) |

Notes: device weights exist only inside bucket `items`. A device appears once per bucket listing it (original and shadow). Rule ids may have gaps. The text compiler prints the default key as `18446744073709551615`; the JSON dump prints `-1`.

## 2. `osd dump` (required)

Top level: `fsid` (cluster identity), `epoch`, `max_osd`, `pools[]`, `osds[]`, `pg_upmap[]`, `pg_upmap_items[]`, `pg_upmap_primaries[]`, `pg_temp[]`, `primary_temp[]`, `require_osd_release`, `crush_version`.

* `pools[]`: `pool` (id), `pool_name`, `type` (1/3), `size`, `min_size`, `crush_rule`, `object_hash`, `pg_num`, `pg_placement_num` (= pgp_num), `flags` (integer; bit 0 hashpspool; bit 19 EC optimizations). **Ignore** `pg_num_target`, `pg_placement_num_target`, `pg_num_pending` (in the fixtures they are stale because the fixtures were edited from a default map; real maps change them during splits/merges, mapping uses `pg_num` and `pg_placement_num` only). Tentacle adds `nonprimary_shards` (a string such as `"{}"`).
* `osds[]` (only OSDs that **exist**): `osd`, `up` (0/1), `in` (0/1, redundant), `weight` (reweight as float), `primary_affinity` (float), `state[]`.
* `pg_upmap[]` `{pgid,osds[]}`; `pg_upmap_items[]` `{pgid,mappings:[{from,to}]}` (NONE = 2147483647); `pg_upmap_primaries[]` `{pgid,primary_osd}` (present in 18.2.8; treat a missing key as empty for older point releases, untested); `pg_temp[]` `{pgid,osds[]}`.
* **Quirk: `primary_temp` is a flat array alternating pgid string and osd integer**, e.g. `["1.0",15,"1.4",33]`, in all three releases (an engine should also accept `[{pgid,osd}]`).
* `pgid` strings: `<pool>.<hex ps>`.
* **Floats:** `weight` and `primary_affinity` are float32 values of `raw/65536` with `raw ≤ 65536`, which float32 represents exactly; `raw = round(value × 65536)`. **[verified]** (fixtures with 0.5, 0.25, 0.8999939, 0.125…).
* OSDs that do not exist are absent from `osds[]`. For CRUSH their reweight is still used (an OSD id still present in the crush map but destroyed). Their value is only visible in `osd tree` (section 3), `reweight` field. An engine without that value must assume `0` and flag affected PGs.

## 3. `osd tree` (required for non-existent OSD weights, otherwise cross-check)

`{nodes:[…], stray:[…]}`. Node: `id,name,type,type_id,children[]` (buckets), devices: `device_class,crush_weight (float, shortened e.g. 3, 0.5),depth,exists (0/1),status ("up"/"down"),reweight (float),primary_affinity (float)`, plus `pool_weights`. `stray` lists OSDs of the OSDMap that are not in the CRUSH tree (same fields). Observed: a non-existent OSD still in CRUSH has `exists:0,status:"down"` and its stored `reweight`. **`children` order is the reverse of the bucket's item order** — never use the tree for item order or weights; use `osd crush dump`. Shadow trees are not shown.

## 4. Known differences Reef 18.2.8 / Squid 19.2.8 / Tentacle 20.2.6 (observed)

* crush dump: Reef has no `tunables.msr_descents`, `msr_collision_tries`, `has_msr_rules`. Squid = Tentacle. MSR rules/steps exist from Squid.
* osd dump: only difference found is `pools[].nonprimary_shards` (Tentacle). All other keys equal (60 pool keys).
* osd tree: identical.
* Placements: identical for all vectors; the balancer's *choices* (`osdmaptool --upmap`) differ between releases, the application of upmap entries does not.
* Not tested: other point releases, Quincy and older (no `pg_upmap_primaries`), Tentacle with `allow_ec_optimizations` pools.

## 5. Float32 weight sets (known inexactness)

`choose_args.weight_set` values are printed as float32(raw/65536). A raw weight ≥ 2^24 (256.0 in dump units: typical for host/rack/root entries of larger clusters) may be off by up to 2^(e−24) raw units (e.g. 16). Experiment `vectors/intermediate/float32_weight_sets.json`: 48 of 1,161 entries were not recovered exactly (max error 16 raw units, relative 2·10^-7), and 0 of 12,000 placements changed. Expected flip rate ≈ 10^-7 per draw. Recommendation: use the JSON, mark choose_args maps with such entries "approximate", and (later) fetch the binary crush map (`osd getcrushmap`) for exactness. Item weights in `buckets[].items[].weight` are integers and exact.

## 6. Other observations

* `osdmaptool --dump json` of Tentacle segfaulted on a map with ≥ 7 OSDs of primary affinity 0 (read-balance score code); the data path used by the engine is unaffected, but the fixtures avoid it.
* Dump of a crush map with a gap of device ids lists the missing ids as `deviceN` entries.
