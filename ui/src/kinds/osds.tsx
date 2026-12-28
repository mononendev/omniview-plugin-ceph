import { useMemo } from 'react';

import type { Cell } from '@omniviewdev/kit';
import type { DetailListRow, DetailTableSection } from '@omniviewdev/runtime/ui/pages/v1';

import { counted, formatBytes, formatPercent, partLabel, partName, partRole, type OSDBody, type ClusterBody, type OSDExplanation, type Ratios, type Shelves } from '../ceph';
import type { CephConnection } from '../data/connection';
import { useAnswer, type Answer } from '../data/useAnswer';
import { useCluster } from '../data/useCluster';
import { useShelves } from '../data/useShelves';
import { ACTIONS, OSD_PAGE, OSD_TYPE } from '../ids';
import { crushLink, osdLink, pgLink, poolLink, shelvesLink, simulateLink } from '../links';
import { fullLevel, osdState, osdStateOrder } from '../model/crush';
import { brokerWords, deviceSlot, drivesOf, ROLE_WORDS, serialWords } from '../model/shelves';
import { OSDExplain } from '../parts/OSDExplain';
import { answerWords } from '../parts/Shared';
import { absent, bytes, known, mono, pairs, ratio, status, text, yesNo } from './cells';
import type { KindColumn, KindDefinition, KindDetail, Row } from './definition';

/** The full ratios of the cluster, which say when an OSD is near full. */
type OSDMore = { readonly ratios: Ratios | undefined };
type OSDRow = Row<OSDBody, OSDMore>;

function useOSDMore(connection: CephConnection): (body: OSDBody) => OSDMore {
  const ratios = useCluster(connection.plugin, connection.connection).cluster?.ratios;
  return useMemo(() => {
    const more = { ratios };
    return () => more;
  }, [ratios]);
}

const NO_DAEMON = 'No daemon has this id';

const osdCell = (osd: OSDBody) => {
  const state = osdState(osd);
  return status(state.label, state.role);
};
const code = (names: readonly string[] | undefined, osd: OSDBody) => (names === undefined || names.length === 0 ? absent(osd, 'metadata') : mono(names.join(', ')));
const size = (kib: number | undefined, osd: OSDBody) => bytes(kib === undefined ? undefined : kib * 1024, osd, 'usage');

const columns: ReadonlyArray<KindColumn<OSDRow>> = [
  { id: 'name', header: 'Name', fit: 'id', cell: (row) => ({ kind: 'ref', text: row.body.name, to: osdLink(row.body.id) }), sort: (row) => row.body.id, numeric: true },
  { id: 'state', header: 'State', fit: 'fixed', width: 188, cell: (row) => osdCell(row.body), sort: (row) => osdStateOrder(row.body), numeric: true },
  { id: 'host', header: 'Host', fit: 'flex', cell: (row) => (row.body.host === undefined ? { kind: 'none', reason: 'No host bucket holds it' } : { kind: 'ref', text: row.body.host, to: crushLink({ select: row.body.host }) }), sort: (row) => row.body.host },
  { id: 'class', header: 'Class', fit: 'fixed', width: 64, cell: (row) => text(row.body.class, 'No device class is set'), sort: (row) => row.body.class },
  {
    id: 'used', header: 'Used', fit: 'fixed', width: 140,
    cell: ({ body, more: { ratios } }) => (body.exists ? ratio(body.utilization === undefined ? undefined : body.utilization / 100, `Used on ${body.name}`, body, 'usage', ratios === undefined ? undefined : [{ at: ratios.nearfull, tone: 'warning' }, { at: ratios.backfillfull, tone: 'error' }]) : { kind: 'none', reason: NO_DAEMON }),
    sort: (row) => row.body.utilization, numeric: true,
  },
  { id: 'size', header: 'Size', fit: 'fixed', width: 88, align: 'end', cell: (row) => (row.body.exists ? size(row.body.kb, row.body) : { kind: 'none', reason: NO_DAEMON }), sort: (row) => row.body.kb, numeric: true },
  { id: 'pgs', header: 'PGs', fit: 'fixed', width: 64, align: 'end', cell: (row) => (row.body.exists ? known(row.body.pgs, row.body, 'usage') : { kind: 'none', reason: NO_DAEMON }), sort: (row) => row.body.pgs, numeric: true },
  { id: 'weight', header: 'Weight', fit: 'fixed', width: 72, align: 'end', cell: (row) => text(row.body.crush_weight?.toFixed(2), 'No CRUSH bucket holds it'), sort: (row) => row.body.crush_weight, numeric: true },
  { id: 'reweight', header: 'Reweight', fit: 'fixed', width: 80, align: 'end', cell: (row) => text(row.body.reweight?.toFixed(2)), sort: (row) => row.body.reweight, numeric: true, hidden: true },
  { id: 'device', header: 'Device', fit: 'flex', cell: (row) => code(row.body.devices, row.body), sort: (row) => row.body.devices?.join(', ') },
  { id: 'version', header: 'Version', fit: 'fixed', width: 80, cell: (row) => known(row.body.version, row.body, 'metadata'), sort: (row) => row.body.version, hidden: true },
];

type PoolShare = OSDExplanation['pools'][number];
type Option = OSDExplanation['config']['options'][number];

const poolColumns: DetailTableSection<PoolShare>['columns'] = [
  { id: 'pool', header: 'Pool', cell: (pool) => ({ kind: 'ref', text: pool.name, to: poolLink(pool.name) }) },
  { id: 'pgs', header: 'PGs here', width: 96, align: 'end', cell: (pool) => ({ kind: 'text', text: String(pool.pgs) }) },
  { id: 'primary', header: 'Leads', width: 96, align: 'end', cell: (pool) => ({ kind: 'text', text: String(pool.primary), tip: 'The placement groups whose clients this OSD serves' }) },
];

const optionColumns: DetailTableSection<Option>['columns'] = [
  { id: 'name', header: 'Option', cell: (option) => ({ kind: 'text', text: option.name, mono: true }) },
  { id: 'value', header: 'Value', cell: (option) => (option.value_hidden ? { kind: 'none', reason: option.secret ? 'A secret is never shown' : 'This connection does not permit configuration values' } : { kind: 'text', text: option.value === undefined || option.value === '' ? '(empty)' : option.value, mono: true }) },
  { id: 'from', header: 'Stored for', width: 164, cell: (option) => ({ kind: 'text', text: option.mask === undefined || option.mask === '' ? option.section : `${option.section}, ${option.mask}` }) },
  { id: 'used', header: 'In force', width: 172, cell: (option) => (option.overridden ? status('Overridden', 'stopped', 'A more specific entry of the same option applies') : option.unclear ? status('One of several', 'info', 'Several entries match equally well by their section; Ceph uses the most specific') : status('Yes', 'healthy', 'Unless a local file or a value set at run time says otherwise; neither is read')) },
];

function configSection(explanation: OSDExplanation): KindDetail['sections'] {
  const { config } = explanation;
  if (config.state !== 'ok' && config.options.length === 0) {
    return [{ kind: 'list', id: 'config', title: 'Stored configuration', placement: 'main', rows: [{ id: 'state', lead: { kind: 'status', label: partLabel(config), role: partRole(config) }, title: { kind: 'text', text: config.state === 'denied' ? 'The credentials of this connection may not read the stored configuration.' : config.state === 'pending' ? `${partName('config')} was not read yet.` : `${partName('config')} could not be read.` } }] }];
  }
  const hidden = config.options.some((option) => option.value_hidden && !option.secret);
  return [
    ...(hidden ? [pairs('config-note', 'Values', [['Values', text('Hidden. The connection has to permit sensitive values (sensitive: true in its entry of clusters.yaml).')]], { labelWidth: 96 })] : []),
    config.options.length === 0
      ? { kind: 'list', id: 'config', title: 'Stored configuration', rows: [{ id: 'none', title: { kind: 'text', text: 'No stored option applies: this OSD uses the defaults, its local file and values set at run time.' } }] }
      : ({ kind: 'table', id: 'config', title: 'Stored configuration', count: config.options.length, columns: optionColumns, rows: config.options, getRowKey: (option: Option) => `${option.section}/${option.mask ?? ''}/${option.name}` } satisfies DetailTableSection<Option>),
  ];
}

/** The shelf and slot of each device of the OSD, or why they are not known. */
function slotSection(osd: OSDBody, slots: Answer<Shelves>): KindDetail['sections'][number] {
  const section = (rows: readonly DetailListRow[]) => ({ kind: 'list' as const, id: 'slot', title: 'Shelf and slot', placement: 'aside' as const, rows: [...rows, { id: 'all', title: { kind: 'ref' as const, text: 'All shelves', to: shelvesLink() } }] });
  const data = slots.data;
  if (data === undefined) {
    return section([
      slots.state === 'failed'
        ? { id: 'failed', lead: { kind: 'status', label: 'Not read', role: 'error' }, title: { kind: 'text', text: answerWords(slots, 'This cluster has no such OSD.') } }
        : { id: 'wait', lead: { kind: 'status', label: 'Reading', role: 'progress' }, title: { kind: 'text', text: 'Reading the drives of its host' } },
    ]);
  }
  const off = brokerWords(data);
  if (off !== undefined) return section([{ id: 'off', lead: { kind: 'status', label: 'Not read', role: 'stopped' }, title: { kind: 'text', text: off.title }, detail: off.hint }]);
  const place = data.osds.find((candidate) => candidate.id === osd.id);
  const devices = place?.devices ?? [];
  if (devices.length === 0) {
    return section([{ id: 'unknown', lead: { kind: 'status', label: 'Not known', role: 'info' }, title: { kind: 'text', text: place?.reason ?? 'Its devices are not known.' } }]);
  }
  const drives = drivesOf(data);
  return pairs(
    'slot', 'Shelf and slot',
    [
      ...devices.flatMap((device): ReadonlyArray<readonly [string, Cell | undefined, boolean?]> => {
        const at = deviceSlot(device, data.shelves);
        const drive = device.drive === undefined ? undefined : drives.get(device.drive);
        const role = ROLE_WORDS[device.role];
        return [
          [`Slot of the ${role} disk`, at === undefined ? { kind: 'status', label: device.drive === undefined ? 'Not known' : 'No slot is known', role: 'info' } : { kind: 'ref', text: `Slot ${at.slot} of ${at.shelf}`, to: shelvesLink({ shelf: at.shelfID, slot: at.slotID }) }, true],
          ['Disk', drive === undefined ? undefined : text([...(device.name === '' ? [] : [device.name]), drive.model ?? 'model not reported'].join(', ')), true],
          ['Serial number', drive === undefined ? undefined : { kind: 'text', text: serialWords(drive, data.sensitive), mono: drive.serial !== undefined }, true],
          ['Why', device.reason === undefined ? undefined : text(device.reason), true],
        ];
      }),
      ['See also', { kind: 'ref', text: 'All shelves', to: shelvesLink() }],
    ],
    { placement: 'aside', labelWidth: 130 },
  );
}

/** The slot of the disk that holds the data of the OSD, for the head of its page. */
function slotFact(osd: OSDBody, slots: Answer<Shelves> | undefined): readonly string[] {
  const device = slots?.data?.osds.find((place) => place.id === osd.id)?.devices?.find((candidate) => candidate.role === 'data');
  const at = device === undefined || slots?.data === undefined ? undefined : deviceSlot(device, slots.data.shelves);
  return at === undefined ? [] : [`slot ${at.slot} of ${at.shelf}`];
}

/** The page of one OSD: its record, and what the backend explains of it once that is there. `slots` is where its drives are, when the page reads it. */
export function osdDetail(osd: OSDBody, answer: Answer<OSDExplanation>, cluster: ClusterBody | undefined, slots?: Answer<Shelves>): KindDetail {
  const state = osdState(osd);
  const explanation = answer.data;
  const waiting: DetailListRow =
    answer.state === 'failed'
      ? { id: 'failed', lead: { kind: 'status', label: 'Not computed', role: 'error' }, title: { kind: 'text', text: answerWords(answer, 'This cluster has no such OSD.') } }
      : { id: 'wait', lead: { kind: 'status', label: 'Computing', role: 'progress' }, title: { kind: 'text', text: 'Reading what the cluster says of this OSD' } };
  return {
    ...(state.role === 'progress' ? {} : { state: { label: state.label, role: state.role } }),
    facts: [...(osd.class === undefined ? [] : [osd.class]), ...(osd.host === undefined ? [] : [`host ${osd.host}`]), ...slotFact(osd, slots), ...(osd.utilization === undefined ? [] : [`${formatPercent(osd.utilization)} used`])],
    ...(explanation === undefined ? {} : { counts: { config: explanation.config.options.length } }),
    sections: [
      pairs('usage', 'Use', [
        ['Used', osd.utilization === undefined ? absent(osd, 'usage') : text(`${formatPercent(osd.utilization)} of ${osd.kb === undefined ? 'an unknown size' : formatBytes(osd.kb * 1024)}`)],
        ['Free', size(osd.kb_avail, osd)],
        ['Metadata', size(osd.kb_used_meta === undefined && osd.kb_used_omap === undefined ? undefined : (osd.kb_used_meta ?? 0) + (osd.kb_used_omap ?? 0), osd)],
        ['Placement groups', known(osd.pgs, osd, 'usage')],
      ], { labelWidth: 130 }),
      pairs('place', 'CRUSH', [
        ['Place', { kind: 'ref', text: explanation === undefined || explanation.location.length === 0 ? 'Show in the CRUSH map' : [...explanation.location].reverse().join(' › '), to: crushLink({ select: osd.name }) }],
        ['CRUSH weight', text(osd.crush_weight === undefined ? undefined : `${osd.crush_weight.toFixed(4)} TiB`, 'No CRUSH bucket holds it')],
        ['Reweight', text(osd.reweight === undefined ? undefined : osd.reweight.toFixed(4))],
        ['Primary affinity', text(osd.primary_affinity)],
        ['If it fails', { kind: 'ref', text: 'Simulate its failure', to: simulateLink({ osds: [osd.id], mode: 'outage' }) }],
      ], { labelWidth: 130 }),
      pairs('device', 'Device and daemon', [
        ['Device', code(osd.devices, osd)],
        ['Model and serial', code(osd.device_ids, osd)],
        ['Rotating disk', osd.rotational === undefined ? absent(osd, 'metadata') : yesNo(osd.rotational)],
        ['Device size', bytes(osd.bdev_bytes, osd, 'metadata')],
        ['Own DB device', osd.dedicated_db === undefined ? absent(osd, 'metadata') : yesNo(osd.dedicated_db)],
        ...(explanation?.devices ?? []).filter((device) => device.wear_level !== undefined).map((device) => ['Wear', text(formatPercent(100 * device.wear_level!))] as const),
        ['Reported host', known(osd.hostname, osd, 'metadata')],
        ['Store', known(osd.objectstore, osd, 'metadata')],
        ['Version', known(osd.version, osd, 'metadata')],
      ], { placement: 'aside', labelWidth: 130 }),
      ...(slots === undefined ? [] : [slotSection(osd, slots)]),
      ...(explanation === undefined || explanation.problems.length === 0
        ? []
        : [{
            kind: 'list' as const, id: 'problems', title: 'Placement groups with problems', placement: 'main' as const, count: explanation.problems.reduce((sum, problem) => sum + problem.count, 0),
            rows: explanation.problems.map((problem): DetailListRow => ({ id: problem.cause, title: { kind: 'text', text: problem.cause.replaceAll('+', ' + ') }, detail: counted(problem.count, 'placement group'), meta: { kind: 'tags', items: problem.examples.slice(0, 4).map((id) => ({ text: id, to: pgLink(id) })) } })),
          }]),
      ...(explanation === undefined
        ? []
        : [{ kind: 'table', id: 'pools', title: 'Pools on this OSD', count: explanation.pools.length, columns: poolColumns, rows: explanation.pools, getRowKey: (pool: PoolShare) => String(pool.pool) } satisfies DetailTableSection<PoolShare>]),
    ],
    tabs: {
      explain: { kind: 'custom', content: <OSDExplain name={osd.name} answer={answer} cluster={cluster} shelves={slots} /> },
      config: { kind: 'overview', sections: explanation === undefined ? [{ kind: 'list', id: 'config', title: 'Stored configuration', rows: [waiting] }] : configSection(explanation) },
    },
  };
}

function useOSDDetail(connection: CephConnection, body: OSDBody | undefined): KindDetail | undefined {
  const answer = useAnswer<OSDExplanation>(connection, ACTIONS.explainOSD, body === undefined ? undefined : { osd: body.id });
  const slots = useShelves(connection, body === undefined || !body.exists ? undefined : { osd: body.id });
  const { cluster } = useCluster(connection.plugin, connection.connection);
  const { data, state, code, message, retry } = answer;
  return useMemo(
    () => (body === undefined ? undefined : osdDetail(body, { data, state, code, message, retry }, cluster, slots)),
    [body, data, state, code, message, retry, cluster, slots],
  );
}

export const OSDS: KindDefinition<OSDBody, OSDMore> = {
  type: OSD_TYPE, listPage: 'list-osd', detailPage: OSD_PAGE, nouns: { one: 'OSD', other: 'OSDs' }, icon: 'hard-drive', identity: 'id', name: (osd) => osd.name,
  columns, defaultSort: { column: 'state', direction: 'ascending' },
  quickFilters: {
    label: 'OSDs',
    filters: [
      { id: 'down', label: 'Down', tone: 'error', test: (row) => row.body.exists && !row.body.destroyed && !row.body.up },
      { id: 'out', label: 'Out', tone: 'warning', test: (row) => row.body.exists && !row.body.destroyed && !row.body.in },
      { id: 'full', label: 'Near full', tone: 'warning', test: (row) => fullLevel(row.body.utilization, row.more.ratios) !== undefined },
    ],
  },
  useMore: useOSDMore,
  firstTab: { id: 'explain', label: 'Explain', icon: 'lightbulb' },
  extraTabs: [{ id: 'config', label: 'Stored configuration', icon: 'settings-2' }],
  useDetail: useOSDDetail,
};
