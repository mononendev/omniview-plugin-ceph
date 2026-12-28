# Placement groups serve no I/O

Clients wait for every object of an inactive placement group. The finding names the cause that the plugin found: OSDs that are down, fewer copies than `min_size`, or groups that cannot peer.

## Look first (read-only)

1. `ceph health detail` lists the inactive placement groups.
2. `ceph pg dump_stuck inactive` shows how long each one waits.
3. `ceph osd tree down` lists the OSDs that are down, by host.
4. In Omniview: the **Failure simulator** of the Ceph plugin shows what each pool needs back.

## Then

- When OSDs are down, start them or their host again. That is usually all.
- When a pool has fewer copies than `min_size` because a host is gone for good, bring its OSDs back if you can.

> **Warning:** Lowering `min_size` (`ceph osd pool set POOL min_size 1`) lets I/O go on with one copy. Writes then exist once, and another failure loses them. Do it only for a short time and only if you accept that risk. Raise it again afterwards.
