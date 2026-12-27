# Acceptance list (turn each line into a test)

Paths are relative to `vectors/`. "Releases" = reef 18.2.8, squid 19.2.8, tentacle 20.2.6 (all agree on every vector).

## A. Primitives
1. A-01 `intermediate/hash.json` `crush_hash32`: every (n, input) gives the stated output, n = 1..5.
2. A-02 `intermediate/hash.json` `str_hash`: rjenkins and linux match for all byte strings (empty, 11/12/13, 23/24/25, 256 bytes, non-ASCII).
3. A-03 `intermediate/object_to_pg.json`: for every object and pool, `stable_mod(hash, pg_num, mask(pg_num))` equals the listed pg (444 cases); `mask(1)=0`.
4. A-04 `intermediate/ln.json`: built RH/LH/LL checksums equal; all 65,536 `ln(u)` hash to `sha256_of_all_65536…`; each listed `[u, ln]` pair matches (includes u = 0, 65535 and every power of two ±1).
5. A-05 `intermediate/straw2_two_item_decisions.json`: winners for all 520 cases (zero weights, ties, weights ≥ 2^31 negative-divisor rule).
6. A-06 pps: HASHPSPOOL and legacy formula, covered end-to-end by C-tests; plus unit test `x = H2(stable_mod(ps,pgp,mask), pool)`.

## B. CRUSH mappings (`crush/<map>.mappings.json`)
Compile nothing: load `maps/<map>.crush_dump.json`, run each case (`rule`, `num_rep` = result_max, `weights` = reweight overrides for the listed OSDs, others 1.0, `x` = 0..n-1) and compare `results[x]` exactly (holes = 2147483647).
7. B-01 `flat6`, `flat10` (single bucket, uneven weights).
8. B-02 `shelves36`: 15 rules (host/rack/shelf failure domains, EC indep, two-step, class ssd/nvme, hybrid, negative num, take device, tries/vary_r/stable steps), 3 failure-domain levels with shelves, zero-weight OSDs, 3 classes, reweights 0 / 0.25 / 0.5 / 0.9.
9. B-03 `edge`: empty bucket, all-zero-weight bucket (returns first item), sparse device ids, `take` of empty bucket gives `[]`.
10. B-04 `tun_legacy|bobtail|firefly|hammer|jewel`: tunables matrix. `tun_legacy` must be **refused** (R2) — it is in the vectors only so a later version can implement the fallback.
11. B-05 `shelves36_bobtail`, `shelves36_args0` (choose_args set 0 with 3 positions and set −1 with ids; `crushtool` uses key 0), `shelves36_args`.
12. B-06 `large1000` (1000 OSDs, 3-level + room): replicated size 3, size 11 indep, rack/host/shelf domains, class ssd.

## C. OSDMap pipeline (`osdmaps/<scenario>.{osd_dump,osd_tree,crush_dump,expected}.json`)
Engine input = the three dumps; compare every PG, all six fields (`expected.pools[pool][ps] = [raw, raw_primary, up, up_primary, acting, acting_primary]`).
13. C-01 `shelves_healthy` 11 pools: replicated/EC, non power-of-two `pg_num=100,pgp_num=96`, legacy pool flags 0, `pgp_num < pg_num`, pool id 100.
14. C-02 `shelves_states`: down OSDs (3,14), out OSD 8, non-existent OSD 20 (weight taken from `osd_tree`), reweights 0.5/0.25/0.9 (hole and shift behaviour of EC vs replicated).
15. C-03 `shelves_args`: pool-specific choose_args (pool 1: 3 positions) and default set (pools 3, 6, 8).
16. C-04 `shelves_overrides`: pg_upmap (valid, shorter, longer, containing out/down OSD), pg_upmap_items (chain, swap, from absent, to present, to out, to down, NONE as from/to, EC holes), pg_upmap_primaries (valid, absent, out, already primary, combined with items), pg_temp (down members, nonexistent, all down, EC holes, key beyond pg_num is ignored), primary_temp (named OSD outside acting, down OSD), primary affinity 0 / partial (replicated shifting, EC not).
17. C-05 `shelves_balanced`: 79 balancer-generated `pg_upmap_items` on replicated and EC pools.
18. C-06 same input must give identical results from the Reef, Squid and Tentacle variants of the dumps (`shelves_states.osd_dump.{reef,squid}.json`): the loader accepts all.
19. C-07 `large1000`: sha256 of canonical text per pool and 96 sample PGs per pool (`expected.json`): pool 1 pg_num 32,768 size 3; pool 2 EC 8+3 pg_num 4,096; pool 3 pg_num 8,192 pgp_num 6,000.

## D. Refusals and validation (no vectors needed; construct inputs by editing a dump)
20. D-01 each of R1–R7 yields an explicit "unsupported" result naming the rule/pool, and other pools are still computed.
21. D-02 dangling bucket id, missing rule, device id ≥ `max_devices` in a step: error, never a panic.
22. D-03 `primary_temp` accepted in flat and object form. `choose_args` key `"-1"`. Rule steps without `op`.
23. D-04 unknown JSON keys ignored; `pg_num_target` etc. ignored.
24. D-05 a `weight_set` entry ≥ 256.0 marks the result "approximate" (JSON_INPUTS 5).

## E. Properties (run on `large1000` and `shelves36`)
25. E-01 determinism: two runs identical; independent of goroutine count/order.
26. E-02 failure domain: for every PG of a `chooseleaf … type T` rule no two members share an ancestor of type T when enough domains exist.
27. E-03 minimal movement: setting one OSD's reweight to 0 changes only PGs that contained it (replicated: others keep their members; indep: others keep their positions).
28. E-04 proportionality: with size 1 and 32,768 PGs on `flat10`, the share of OSD i is within 3σ of `w_i/Σw` (binomial).
29. E-05 zero CRUSH weight OSDs never selected unless every sibling is zero.

## F. Performance (single core unless stated; machine ≥ 3 GHz class)
Reference: the C implementation computes 32,768 placements on `large1000` in 0.62 s (rule 0, size 3), 0.55 s (rack), 1.49 s (EC 11), 1.05 s (EC 6), including process start (measured with `crushtool --test`, tentacle); `osdmaptool` produced all 44,000 PGs of the `large1000` scenario in 4–7 s with text output.
30. F-01 `large1000`, pool 1: 32,768 PGs, raw+up+acting, ≤ 1.5 s single-threaded, ≤ 0.4 s with 8 workers.
31. F-02 pool 2 (EC 8+3, 4,096 PGs) ≤ 0.5 s; all three pools ≤ 3 s single-threaded.
32. F-03 loading `large1000.*.json` (≈ 1.1 MB) and building the engine ≤ 0.3 s; memory ≤ 100 MB for the whole run.
33. F-04 recomputation after changing one OSD's reweight (full pool) must not reload JSON.
34. F-05 no allocation per draw in the straw2 inner loop (benchmark: ≥ 20 M draws/s).
