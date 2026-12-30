import type { S3User } from '../../data/useStorage';

// How the object gateway writes a user as the owner of a bucket and as an entry of `user list`: rgw_user::to_str in src/rgw/rgw_user_types.h (the same in Ceph 18, 19 and 20):
//   id; tenant$id; tenant$ns$id; $ns$id.
// Since Ceph 19 a bucket can also be owned by an account, whose id is "RGW" and 17 digits (validate_id in src/rgw/rgw_account.cc).

/** The user as the gateway writes it: `tenant$id`, or `id` without a tenant. */
export const userKey = (user: Pick<S3User, 'tenant' | 'id'>): string => (user.tenant === '' ? user.id : `${user.tenant}$${user.id}`);

export type Owner = { readonly kind: 'user'; readonly tenant: string; readonly id: string } | { readonly kind: 'account' } | { readonly kind: 'namespaced' };

/** Who the owner of a bucket is: a user of the user list, an account, or a user in a namespace (which the user list does not show as a plain user). */
export function ownerRef(owner: string): Owner {
  if (/^RGW\d{17}$/.test(owner)) return { kind: 'account' };
  const parts = owner.split('$');
  if (parts.length === 1) return { kind: 'user', tenant: '', id: owner };
  if (parts.length === 2 && parts[0] !== '') return { kind: 'user', tenant: parts[0] ?? '', id: parts[1] ?? '' };
  return { kind: 'namespaced' };
}
