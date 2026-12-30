import { expect, test } from 'vitest';

import { IMAGE_PAGE, IMAGE_TYPE, S3_BUCKET_PAGE, S3_BUCKET_TYPE, S3_USER_PAGE, S3_USER_TYPE, storageTarget } from './storage';

// A record that the palette found opens the page of that object: the id of a record is what the plugin made of the object's names (the ids of
// pkg/plugin/storage.go), and the page is addressed by the names.
test('an image id opens the page of its pool, namespace and name', () => {
  expect(storageTarget(IMAGE_TYPE, 'vms/vm-100-disk-0')).toEqual({ page: IMAGE_PAGE, params: { pool: 'vms', image: 'vm-100-disk-0' } });
  expect(storageTarget(IMAGE_TYPE, 'k8s/csi/vol-1')).toEqual({ page: IMAGE_PAGE, params: { pool: 'k8s', namespace: 'csi', image: 'vol-1' } });
});

test('a bucket id opens the page of its tenant and name', () => {
  expect(storageTarget(S3_BUCKET_TYPE, 'photos')).toEqual({ page: S3_BUCKET_PAGE, params: { bucket: 'photos' } });
  expect(storageTarget(S3_BUCKET_TYPE, 'acme/photos')).toEqual({ page: S3_BUCKET_PAGE, params: { tenant: 'acme', bucket: 'photos' } });
});

test('a user id is written as the gateway writes it: id, or tenant$id', () => {
  expect(storageTarget(S3_USER_TYPE, 'alice')).toEqual({ page: S3_USER_PAGE, params: { user: 'alice' } });
  expect(storageTarget(S3_USER_TYPE, 'acme$bob')).toEqual({ page: S3_USER_PAGE, params: { tenant: 'acme', user: 'bob' } });
});

// A record that no page is addressed by opens nothing, rather than a page that reads another object.
test('an id that names no object of a page opens nothing', () => {
  for (const [type, id] of [[IMAGE_TYPE, 'vms'], [IMAGE_TYPE, 'a/b/c/d'], [S3_BUCKET_TYPE, 'a/b/c'], [S3_BUCKET_TYPE, 'unreadable:0badf00d'], [S3_USER_TYPE, 'ns$a$b'], [S3_USER_TYPE, 'unreadable:0badf00d'], [S3_USER_TYPE, '']] as const) {
    expect(storageTarget(type, id), `${type} ${id}`).toBeUndefined();
  }
  expect(storageTarget('ceph::v1::Pool', 'a')).toBeUndefined();
});
