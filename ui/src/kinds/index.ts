import type { PageV1 } from '@omniviewdev/runtime/ui/pages/v1';
import type { IconName } from '@omniviewdev/kit';

import type { Unread } from '../ceph';
import type { KindDefinition } from './definition';
import { OSDS } from './osds';
import { detailPage, listPage } from './pages';
import { PGS } from './pgs';
import { POOLS } from './pools';
import { FILESYSTEMS, MANAGERS, METADATA_SERVERS, MONITORS } from './services';

/** A type as the sidebar and the palette need it, with its two pages. */
export type KindEntry = { readonly type: string; readonly label: string; readonly icon: IconName; readonly listPage: string; readonly detailPage: string; readonly identity: 'id' | 'name'; readonly pages: Readonly<Record<string, PageV1>> };

const entry = <TBody extends { readonly unread?: readonly Unread[] }, TMore>(kind: KindDefinition<TBody, TMore>): KindEntry => ({
  type: kind.type, label: kind.nouns.other, icon: kind.icon, listPage: kind.listPage, detailPage: kind.detailPage, identity: kind.identity,
  pages: { [kind.listPage]: listPage(kind), [kind.detailPage]: detailPage(kind) },
});

/** The types whose lists stand beside the Overview, in the order of the sidebar. */
export const STORAGE_KINDS: readonly KindEntry[] = [entry(POOLS), entry(OSDS), entry(PGS)];
/** The daemons of the cluster and what they serve. */
export const SERVICE_KINDS: readonly KindEntry[] = [entry(MONITORS), entry(MANAGERS), entry(METADATA_SERVERS), entry(FILESYSTEMS)];
export const KIND_ENTRIES: readonly KindEntry[] = [...STORAGE_KINDS, ...SERVICE_KINDS];
