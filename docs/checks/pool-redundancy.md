# A pool keeps too few copies

A pool with size 1 loses data when one disk fails. A pool with `min_size` 1 takes writes that exist only once.

## Look first (read-only)

1. `ceph osd pool get POOL size` and `ceph osd pool get POOL min_size`.
2. `ceph df` shows whether there is room for more copies.

## Then

- `ceph osd pool set POOL size 3` and `ceph osd pool set POOL min_size 2` for a replicated pool.
- A scratch pool can be meant to keep one copy: mute `POOL_NO_REDUNDANCY` in Ceph (`ceph health mute POOL_NO_REDUNDANCY`) and the plugin leaves it alone.

> **Warning:** More copies take more raw space at once, and data moves while they are made.
