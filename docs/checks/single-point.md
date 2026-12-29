# Pools depend on the disks of one host

Some placement groups keep every copy, or more chunks than the pool can lose, on the disks of one host. If those disks are lost, the pool loses data. If only the server is off, I/O to them stops.

## Look first (read-only)

1. `ceph osd pool ls detail` shows the rule of each pool.
2. `ceph osd crush rule dump RULE` shows its failure domain: `osd` or a bucket below the host keeps copies on one host.
3. In Omniview: the **Failure simulator** of the Ceph plugin shows which placement groups lose data, and **Shelves** which disks share a shelf.

## Then

> **Warning:** Changing the rule moves the data of the pool. It takes time and load, and needs room on the target OSDs.

- Move the pool to a rule that spreads over hosts: `ceph osd pool set POOL crush_rule RULE`.
