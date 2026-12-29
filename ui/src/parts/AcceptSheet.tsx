import { ChoiceCards, Field, FormActions, Notice, Sheet, Stack, Text, TextArea } from '@omniviewdev/kit';
import { useState } from 'react';

import type { NextAction } from '../ceph';

/** The longest note the backend keeps (`analysis.MaxNoteBytes`). */
const MAX_NOTE = 500;

type AcceptSheetProps = {
  readonly action: NextAction;
  /** Accepts the risk; answers why it could not, or nothing when it did. */
  readonly accept: (scope: string, note: string) => Promise<string | undefined>;
  readonly onClose: () => void;
};

/** Asks a person whether a risk of the design is accepted: what that means in the backend's words, with the numbers of today, and for how much. Cancel has the focus. */
export function AcceptSheet({ action, accept, onClose }: AcceptSheetProps) {
  const scopes = action.accept?.scopes ?? [];
  const [scope, setScope] = useState(scopes[0]?.scope ?? '');
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const chosen = scopes.find((item) => item.scope === scope);
  const long = new TextEncoder().encode(note.trim()).length > MAX_NOTE;
  const submit = async () => {
    setBusy(true);
    setError(undefined);
    const failed = await accept(scope, note.trim());
    setBusy(false);
    if (failed === undefined) onClose();
    else setError(failed);
  };
  return (
    <Sheet
      title="Accept this risk"
      icon="shield-check"
      meta={action.title}
      onClose={onClose}
      footer={
        <FormActions
          autoFocus="cancel"
          cancel={{ label: 'Cancel', onSelect: onClose }}
          primary={{ label: 'Accept', onSelect: () => void submit(), busy, ...(chosen === undefined ? { disabledReason: 'Choose what to accept.' } : long ? { disabledReason: 'The note is too long.' } : {}) }}
        />
      }
    >
      <Stack gap={12}>
        {scopes.length < 2 ? null : <ChoiceCards label="What to accept" value={scope} onValueChange={setScope} groups={[{ id: 'scopes', title: 'What to accept', options: scopes.map((item) => ({ value: item.scope, title: item.label })) }]} />}
        {chosen === undefined ? null : <Text>{chosen.sentence}</Text>}
        <Field label="Note" aside="optional" layout="stacked">
          <TextArea value={note} onValueChange={setNote} rows={2} maxBytes={MAX_NOTE} placeholder="Why this is fine for you" />
        </Field>
        <Text tone="muted">Nothing in the cluster changes, and faults are always shown. The risk comes back when it becomes worse.</Text>
        {error === undefined ? null : (
          <Notice tone="error" title="It was not accepted" live="alert">
            {error}
          </Notice>
        )}
      </Stack>
    </Sheet>
  );
}
