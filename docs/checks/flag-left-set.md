# A maintenance flag is still set

Flags such as `noout`, `norebalance` or `noscrub` are set for a maintenance and are easy to forget. While `noout` is set, Ceph does not rebuild the data of an OSD that fails. The finding counts from when the flag was set, as the cluster log says, or from when the plugin first saw it.

## Look first (read-only)

1. `ceph osd dump | grep flags` shows the flags.
2. `ceph osd tree down` shows whether a maintenance is still going on.

## Then

- When the maintenance is over: `ceph osd unset FLAG`, such as `ceph osd unset noout`.
- When the flag is meant to stay, mute the check in Ceph (`ceph health mute OSDMAP_FLAGS`): the plugin leaves a muted check alone. The mute hides every flag of the check, also one that is set later. Only `pauserd` and `pausewr`, which stop client I/O, are reported despite the mute (`cluster.client-io-paused`).
