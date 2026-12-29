// Package placement is an offline Ceph placement engine. From the JSON of
// `ceph osd crush dump`, `ceph osd dump` and `ceph osd tree` it computes, for
// every placement group, the raw CRUSH result, the up set and the acting set
// (with upmap, primary affinity, pg_temp and primary_temp), the PG of an
// object, the movement between two snapshots (Compare) and the failure-group
// protection of a pool (Snapshot.Protects).
//
// The engine is a clean-room implementation of the behavioural specification
// in docs/placement. Its results were checked against the vectors of Ceph
// 18.2.8, 19.2.8 and 20.2.6, which cover the bobtail, firefly, hammer and
// jewel tunable profiles; other point releases and other combinations of old
// tunables were not compared between releases. It is exact or it refuses: everything the specification does not define returns an
// *UnsupportedError (errors.Is(err, ErrUnsupported)) that names the pool,
// rule or bucket, and other pools are still computed.
//
// Snapshots are immutable and safe for concurrent use. Snapshot.Derive
// creates a changed copy (OSD out/in/down/up, reweight, primary affinity,
// pool rule or size, CRUSH weight, moved bucket, replaced CRUSH map) without
// decoding again. Long computations honour context cancellation.
//
// The 256 "LL" constants of the CRUSH logarithm are data, licensed
// separately, in package lltable.
package placement
