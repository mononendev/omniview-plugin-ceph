import type { Cell, IconName, StatusRole } from '@omniviewdev/kit';
import type { DetailSection, DetailTab, DetailTabContent, ListQuickFilters } from '@omniviewdev/runtime/ui/pages/v1';
import type { HostRecord } from '@omniviewdev/runtime/ui/v2';

import type { Unread } from '../ceph';
import type { CephConnection } from '../data/connection';

/** One listed object: its body, the host's record of it, and what the page joins to it. */
export type Row<TBody, TMore = undefined> = { readonly key: string; readonly id: string; readonly body: TBody; readonly record: HostRecord; readonly more: TMore };

export type KindColumn<TRow> = {
  readonly id: string;
  readonly header: string;
  /** `id`: the name of the object, which links to its page. */
  readonly fit: 'id' | 'flex' | 'fixed';
  readonly width?: number;
  readonly align?: 'end';
  readonly cell: (row: TRow) => Cell;
  /** The value the column sorts by. Absent: the column does not sort. */
  readonly sort?: (row: TRow) => string | number | undefined;
  /** The values of `sort` are numbers. */
  readonly numeric?: true;
  readonly hidden?: true;
};

/** What the page of one object adds to its record: the sections and the tabs. */
export type KindDetail = {
  readonly state?: { readonly label: string; readonly role: Exclude<StatusRole, 'progress'> };
  readonly facts?: readonly string[];
  readonly sections: readonly DetailSection[];
  readonly tabs?: Readonly<Record<string, DetailTabContent>>;
  readonly counts?: Readonly<Record<string, number>>;
};

/** What a resource type is to the plugin: its words, its columns and its page. The one list page and the one detail page draw every type from it. */
export type KindDefinition<TBody extends { readonly unread?: readonly Unread[] }, TMore = undefined> = {
  readonly type: string;
  /** The part of the cluster that gives the type its records: why there is no list when it was not read. */
  readonly part: string;
  readonly listPage: string;
  readonly detailPage: string;
  readonly nouns: { readonly one: string; readonly other: string };
  readonly icon: IconName;
  /** The route parameter that names an object, and whether it is its name or its id. */
  readonly identity: 'id' | 'name';
  readonly name: (body: TBody) => string;
  readonly columns: ReadonlyArray<KindColumn<Row<TBody, TMore>>>;
  readonly defaultSort: { readonly column: string; readonly direction: 'ascending' | 'descending' };
  readonly quickFilters?: ListQuickFilters<Row<TBody, TMore>>;
  /** What the list joins to each record, read once for the page. */
  readonly useMore: (connection: CephConnection) => (body: TBody) => TMore;
  /** The tab the page opens on, which answers the question a person comes with; the facts of the record follow it. */
  readonly firstTab?: DetailTab;
  readonly extraTabs?: readonly DetailTab[];
  readonly useDetail: (connection: CephConnection, body: TBody | undefined, more: TMore | undefined) => KindDetail | undefined;
};

/** A type whose rows are its records alone. */
export const nothingMore = (): (() => undefined) => noMore;
const noMore = (): undefined => undefined;
