# A pool is full or nearly full

A pool takes no writes when it reaches its quota or when an OSD it uses is full.

## Look first (read-only)

1. `ceph df detail` shows each pool's use and quota.
2. `ceph osd pool get-quota POOL`.
3. `ceph osd df tree` for the OSDs.

## Then

- Raise or remove the quota: `ceph osd pool set-quota POOL max_bytes BYTES`.
- Make room on the OSDs (see "An OSD is full").
