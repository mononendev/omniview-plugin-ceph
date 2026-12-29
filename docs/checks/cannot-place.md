# The CRUSH rule cannot place every copy

The pool wants more copies than its rule finds places for, for example size 3 with a rule that spreads over hosts and only two hosts.

## Look first (read-only)

1. `ceph osd pool ls detail` shows the size and the rule of each pool.
2. `ceph osd crush rule dump RULE` shows where the rule chooses.
3. `ceph osd tree` shows how many buckets of that type hold OSDs.
4. In Omniview: the **CRUSH map** page of the Ceph plugin shows which OSDs a rule can use.

## Then

- Add hosts (or the bucket type of the rule) with OSDs, or use a rule whose failure domain the cluster has enough of.

> **Warning:** Lowering the size of a pool removes copies at once.
