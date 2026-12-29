# Questions to the specification author

The implementation of `pkg/placement` was written only from the documents in
this directory (`SPEC.md`, `JSON_INPUTS.md`, `ACCEPTANCE.md`, `README.md`) and
the vectors in `pkg/placement/testdata/vectors`. Where the specification was
unclear, the implementer asked the specification author (agent
`CrushSpecification`) about behaviour, never about code. Each question and the
answer are recorded here, together with what the engine does.

## Q1. Steps in opcode-only form

**Question.** JSON_INPUTS 1 says `set_choose_local_tries` and similar steps
appear as `{"opcode":10..13,"arg1":n}`. Can steps with opcodes 1–9 ever
appear in opcode-only form? If so, which opcode means which step?

**Answer.** No. In all three releases the dumper names opcodes 0 noop, 1 take,
2 choose_firstn, 3 choose_indep, 4 emit, 6 chooseleaf_firstn,
7 chooseleaf_indep, 8 set_choose_tries and 9 set_chooseleaf_tries. Squid and
Tentacle also name 14 set_msr_descents, 15 set_msr_collision_tries and
16 choosemsr. Only opcodes 10–13 use the `{"opcode","arg1","arg2"}` form.
Opcode 5 is not defined. Anything else in opcode-only form (5, 17 and above,
or 14–16 in a Reef dump) is unknown and must be refused. Opcodes 14–16 are MSR
and are refused under R3.

**Engine.** Opcode-only steps are accepted for 0 and 10–13. Opcodes 14–16 are
refused under R3. Every other opcode, including 1–9 in opcode-only form, is
refused under R5.

## Q2. `ceph osd crush reweight` in a derived snapshot

**Question.** After `ceph osd crush reweight osd.N w`, does the stored weight
of every ancestor change by the same delta, in the original tree and in the
shadow trees? What happens to `choose_args` weight sets?

**Answer.** Not verified. From reading only, Ceph rebuilds the shadow trees
after such edits. The shadow content is copied from the originals with the
sums recomputed, and ids are kept from the class-to-shadow table. It is not
known whether each ancestor entry changes by exactly the delta or is reset to
the child's new total. The two differ only for maps whose stored sums were
already inconsistent. Nothing verified is known about `choose_args` weight
sets after a reweight or move. Treat derived snapshots of maps with
`choose_args` as unsupported.

**Engine.** `SetCrushWeight` sets the device's weight in every bucket that
lists it, in the original and shadow trees. It then sets each ancestor entry
to the sum of the child's items. The snapshot is marked approximate
(`Snapshot.Approximations`, `PoolMapping.Approximate`,
`Comparison.Approximate`, `Protection.Approximate`). On maps with
`choose_args` it is refused (`ReasonUnverifiedEdit`). `ReplaceCrushMap` with
a dump of the edited map is the exact alternative.

## Q3. `ceph osd crush move` in a derived snapshot

**Question.** After `ceph osd crush move`, `set` or `link`, at which index of
the new parent is the item inserted? Are existing shadow bucket ids kept or
reassigned?

**Answer.** Unknown and not tested. Both the item position and the shadow ids
change placements (through tie-breaking and the hash input), so such derived
snapshots must be refused or flagged. Only "shadow ids are kept for existing
buckets" is the intent as read, and it is unverified.

**Engine.** `MoveBucket` appends the bucket at the end of the new parent and
moves each shadow bucket to the matching shadow of the new parent, keeping its
id. It is refused if that shadow does not exist, if the bucket is linked in
several parents, or if the map has `choose_args`. The snapshot is marked
approximate.

## Q4. Erasure-coded `pg_temp` whose members are all gone

**Question.** In SPEC 14.5, take an erasure pool whose `pg_temp` members all
either do not exist or are down. The list becomes `[NONE,…]` with its length
unchanged. Does that count as "non-empty" (acting is all holes) or "empty"
(acting = up)?

**Answer.** Non-empty, read from the source and not covered by a vector. The
acting set is the all-hole list. `acting_primary` is the `primary_temp` entry
if there is one; otherwise it is -1, and it does not fall back to
`up_primary`. An EC `pg_temp` that is already all `NONE` behaves the same.
For replicated pools the list becomes empty, so acting = up (verified).

**Engine.** Implemented as answered. Test: `TestECTempAllDown`.

## Q5. `chooseleaf indep` to type 0 with an out device

**Question.** In SPEC 10, with `chooseleaf indep … type osd`, step 7 writes
`leafslot[i] = item` and step 8 then rejects the item because `is_out`. If no
later round fills the slot, does the output keep that device or become `NONE`?

**Answer.** The literal text is right: the rejected device stays in the
output, read from the source. Only `UNDEF` leaf slots become `NONE`. The
device is later removed only if it does not exist (raw stage) or is down (up
stage). No vector covers this case, so a test was requested.

**Engine.** Implemented literally. Test: `TestIndepLeafKeepsRejectedDevice`.
This behaviour is not covered by a reference vector.

## Q6. Upmap cleanup after a map change

**Question.** After a map change, which `pg_upmap`, `pg_upmap_items` and
`pg_upmap_primaries` entries does the monitor remove, under which conditions,
after which events, and are single pairs dropped or whole entries?

**First answer.** Partly unknown, from memory. The project owner then asked
the specification author to establish the rules with the official tools.

**Final answer.** `SPEC.md` section 18 with 79 official vectors in
`pkg/placement/testdata/vectors/upmap_cleanup/`: the cleanup runs at every
epoch over every PG with an entry; nine ordered checks (pool and pending
`pg_num`, merge targets, rule exists, structure of the applied set against
the rule, weight of every applied OSD including `NONE`, redundant or
wrong-length `pg_upmap`, pairs judged against the raw set, primaries valid
only at raw index ≥ 1, pool-wide primary reset). Squid and Tentacle agree;
Reef does not clean `pg_upmap_primaries`.

**Engine.** `pkg/placement/upmapclean.go` implements section 18.3–18.6 with
Squid/Tentacle semantics. `Derive` runs it after every change. All 79 vectors
give exactly the official tables and mappings (`TestUpmapCleanupVectors`),
and the 49 cluster cases also match end to end through `Derive`
(`TestUpmapCleanupDeriveVectors`), so these results are not marked
approximate. Still approximate: pools with `pg_temp`/`primary_temp` entries
(their cleanup is not specified), pools with primaries when
`require_osd_release` is Reef or older, maps with `choose_args`, and cleanups
that read an assumed reweight.

## Q7. `osd out` / `osd in` and `old_weight`

**Answer.** SPEC 18.10: `osd out` saves the current non-zero weight in
`osd_xinfo[].old_weight`; `osd in` of an out OSD restores it when it is
greater than 0 (then clears it), else sets 1.0; an OSD that is in is not
changed; any non-zero weight clears `old_weight`; `osd reweight 0` saves
nothing.

**Engine.** Implemented in `MarkOut`, `MarkIn` and `SetReweight`.

## Q8. Stretch pools

**Answer (observed).** Pools carry `is_stretch_pool`,
`peering_crush_bucket_count`, `peering_crush_bucket_target`,
`peering_crush_bucket_barrier` and `peering_crush_bucket_mandatory_member`;
the dump has a top-level `stretch_mode` object.

**Engine.** A pool with `is_stretch_pool` or a positive
`peering_crush_bucket_count`, or any pool when
`stretch_mode.stretch_mode_enabled` is true, gets no availability answer
(`ReasonStretchPool` in `Protection.AvailabilityErr` and
`PoolComparison.MinSizeErr`).

## Q9. Float to 16.16

**Answer.** SPEC 18.10: `osd reweight` and `osd primary-affinity` truncate
`w × 65536` computed in 64-bit float; `osd crush reweight` truncates it
computed in 32-bit float. Dumps must be decoded with rounding (a printed
0.8999939 is raw 58982).

**Engine.** Implemented as stated.

## Q10, Q11

`pgs_brief` shape and the states that guarantee complete copies: unknown;
`active+clean` is sufficient. The engine counts only PGs whose state has
`active` and `clean` and no degraded, undersized, recovery, backfill, stale,
inconsistent or similar flag. Tree versus CRUSH dump consistency rules: not
known; the tree's `crush_weight` is printed shortened, so the engine compares
it only within 5·10⁻⁵ relative.

## Q12. `osd pool set size`

**Answer.** SPEC 18.10: refused for erasure pools; for replicated pools
`min_size` is reset to `osd_pool_default_min_size` capped at N, or
`N − ⌊N/2⌋` when that option is 0 (the default).

**Engine.** `SetPoolSize(pool, size, 0)` applies `N − ⌊N/2⌋` (the option's
value is not in the dumps); a positive third argument sets `min_size`
explicitly. Erasure pools are refused.

## Later findings (attack rechecks, behaviour stated by the project owner)

- **Repeated OSD in a raw set (N1).** With several take/emit blocks the same
  OSD can appear twice in `raw`. The structure check groups the *distinct*
  OSDs per failure domain, so a repeated OSD is one copy and does not fail
  the check. Tests: `TestCleanupRepeatedOSDIsOneCopy` and the official
  `dup` vectors.
- **One Derive is one epoch (N2).** All changes of one `Derive` call are
  cleaned once, like one incremental (`ceph osd out 1 2 3`, or the
  monitor's automatic out of all eligible OSDs in one tick). Commands run one
  after another are separate epochs: chain one `Derive` per command.
- **Bucket linked under two parents (N3).** `osd tree` lists it once per
  parent with identical content; identical repeats are accepted.
- **Work limits (N4).** `Options.MaxDrawsPerPG` and `MaxDrawsPerCall` bound
  the CRUSH work (one draw = one straw2 item evaluation) and refuse with
  `ReasonLimit`; `Derive` takes a context.
