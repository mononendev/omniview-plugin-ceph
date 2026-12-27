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
