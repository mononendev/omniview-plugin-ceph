# Scrubs found damaged data

A scrub found copies of an object that differ.

## Look first (read-only)

1. `ceph health detail` names the inconsistent placement groups.
2. `rados list-inconsistent-obj PGID --format=json-pretty` says which copy differs and why (a read error, a checksum, the size).
3. Look at the disk of the OSD that holds the bad copy: `smartctl -a /dev/DEVICE` on its host, and the kernel log.

## Then

> **Warning:** `ceph pg repair PGID` replaces the copies that Ceph judges bad. If the primary holds the bad copy, an old Ceph can copy the wrong one. Read the output of `list-inconsistent-obj` first. When the disk has errors, replace the disk.
