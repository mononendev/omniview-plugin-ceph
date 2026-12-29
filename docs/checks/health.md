# Ceph reports a health check

Ceph raised a health check that no other check of the plugin judges: a monitor out of quorum (`MON_DOWN`), no active manager (`MGR_DOWN`), clock skew (`MON_CLOCK_SKEW`), slow operations (`SLOW_OPS`), a device that is predicted to fail (`DEVICE_HEALTH`), a recent crash (`RECENT_CRASH`), or a check of a newer Ceph release. The part of the finding is the code of the check.

## Look first (read-only)

1. `ceph health detail` says what the check is about.
2. The documentation of the code: https://docs.ceph.com/en/latest/rados/operations/health-checks/

## Then

- Follow what the documentation of the code says.
- When the check is known and accepted, mute it in Ceph: `ceph health mute CODE 1w`. The plugin leaves a muted check alone.
