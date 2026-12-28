import { Button, KeyValue, Notice, SectionCard, Status, type StatusRole } from '@omniviewdev/kit';

import { timeWords, type ClusterTransport } from '../ceph';
import { STATE_LABELS } from '../ssh/hostKey';
import styles from './parts.module.css';

const ROLES: Readonly<Record<string, StatusRole>> = { connected: 'healthy', lost: 'attention', failed: 'error' };

/** The nodes in the order in which they are tried, with the one that is used. */
export const orderWords = (transport: ClusterTransport): string | undefined =>
  transport.nodes === undefined ? undefined : transport.nodes.length < 2 ? 'None: this connection has only one node' : transport.nodes.map((node) => (node === transport.node ? `${node} (${transport.state === 'connected' ? 'in use' : 'tried last'})` : node)).join(', then ');

/** The node for the header of the Overview, where a failover is seen without a scroll. */
export const nodeFact = (transport: ClusterTransport): string => {
  const via = transport.via === 'kubernetes' ? 'Toolbox pod' : 'SSH';
  return transport.state !== 'connected' ? `${via}: ${transport.node}, ${(STATE_LABELS[transport.state] ?? transport.state).toLowerCase()}` : `${via}: ${transport.node}${(transport.passed ?? []).length === 0 ? '' : ' after a failover'}`;
};

/** Which node or toolbox pod runs ceph now, which would be next, and why a node or the pod was left or cannot be used. */
export function SSHCard({ transport, onOpen }: { readonly transport: ClusterTransport; readonly onOpen: (() => void) | undefined }) {
  const { failure } = transport;
  const passed = transport.passed ?? [];
  const toolbox = transport.via === 'kubernetes';
  return (
    <SectionCard title={toolbox ? 'Rook toolbox' : 'SSH'} pad {...(onOpen === undefined || toolbox ? {} : { actions: <Button size="row" variant="ghost" onClick={onOpen}>SSH host key</Button> })}>
      <div className={styles.pane}>
        {failure === undefined ? null : <Notice tone={transport.state === 'failed' ? 'error' : 'warning'} title={`${transport.node}: ${failure.title}`}>{[failure.message, failure.suggestion].filter(Boolean).join(' ')}</Notice>}
        {transport.insecure_tls === true ? (
          <Notice tone="warning" title="The certificate of the API server is not checked">
            The kubeconfig of this connection sets insecure-skip-tls-verify: whoever sits between Omniview and the Kubernetes API can read the answers, change them, and use the credentials. Give the context the authority of the cluster (certificate-authority-data) instead.
          </Notice>
        ) : null}
        {transport.wrong_cluster === undefined ? null : (
          <Notice tone="error" title={`${transport.node} is in another cluster`}>
            {toolbox
              ? `It answers with the fsid ${transport.wrong_cluster}. The plugin does not use it: check the context and the namespace of the connection.`
              : `It answers with the fsid ${transport.wrong_cluster}. The plugin does not use it, and does not try the next node: check the hosts of the connection.`}
          </Notice>
        )}
        <KeyValue
          labelWidth={130}
          rows={[
            { label: transport.state === 'connected' ? (toolbox ? 'Runs ceph in pod' : 'Runs ceph on') : 'Tried last', value: transport.node },
            { label: 'State', value: <Status role={ROLES[transport.state] ?? 'info'}>{STATE_LABELS[transport.state] ?? transport.state}</Status> },
            { label: 'Since', value: timeWords(transport.since) },
            ...(toolbox ? [] : [{ label: 'Failover', value: orderWords(transport) }]),
          ]}
        />
        {passed.length === 0 ? null : (
          <ul className={styles.passed} aria-label="Nodes that did not answer">
            {passed.map((node) => (
              <li key={node.node}>
                <Status role="attention">{`${node.node} was left:`}</Status> {`${node.title}. ${node.message}`}
              </li>
            ))}
          </ul>
        )}
      </div>
    </SectionCard>
  );
}
