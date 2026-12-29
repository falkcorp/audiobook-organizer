// file: web/src/components/inbox/HeldCard.tsx
// guid: fb37778e-66d2-4276-a925-d185f89e7fb3

import { useState } from 'react';
import { Button, Card, CardActions, CardContent, Link, Typography } from '@mui/material';
import { BOOKS_PERMISSIONS } from '../../generated/permissions';
import { useHasPermission } from '../../hooks/useLibraryPermission';
import { dismissHeldImport, type HeldImport, type HeldNote } from '../../services/api';
import { errorText } from '../../mobile/useLoad';
import { HELD_WHY } from './heldWhy';
import { NeedsYou } from './NeedsYou';
import { useInboxNav } from './useInboxNav';

const when = (at: string) => new Date(at).toLocaleString();

function Note({ note }: { note: HeldNote }) {
  const { openBook } = useInboxNav();
  const files = note.files ?? [];
  const more = note.file_count - files.length;
  return (
    <>
      <NeedsYou warn={note.kind === 'unreadable' || note.kind === 'missing_audio'}>
        {HELD_WHY[note.kind] ?? 'It was left out of the library.'}
        {note.reason && ` (${note.reason})`}
      </NeedsYou>
      {files.length > 0 && (
        <Typography variant="body2" color="text.secondary" sx={{ overflowWrap: 'anywhere' }}>
          {files.join(', ')}
          {more > 0 && ` and ${more.toLocaleString()} more`}
        </Typography>
      )}
      {note.books.map((b) => (
        <Typography key={b.id} variant="body2">
          <Link component="button" onClick={() => openBook(b.id)}>
            {b.title || 'Untitled book'}
          </Link>
          {b.trashed && ' (in the trash)'}
        </Typography>
      ))}
    </>
  );
}

/** Files that are not in the library, and why. Hiding one changes no file. */
export function HeldCard({
  item,
  onDone,
  onError,
}: {
  item: HeldImport;
  onDone: (text: string) => void;
  onError: (text: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const canHide = useHasPermission(BOOKS_PERMISSIONS.SCAN);
  const waits = item.notes.every((n) => n.kind === 'downloading' || n.kind === 'recent');
  const hide = async () => {
    setBusy(true);
    try {
      await dismissHeldImport(item.id);
      onDone(`"${item.title}" is hidden here until a scan finds something else.`);
    } catch (e) {
      onError(errorText(e));
      setBusy(false);
    }
  };
  return (
    <Card variant="outlined" data-testid={`held-card-${item.id}`}>
      <CardContent sx={{ pb: 1 }}>
        <Typography variant="body1">
          {item.title}
          {item.author && ` by ${item.author}`}
        </Typography>
        {item.folder && (
          <Typography variant="body2" color="text.secondary" sx={{ overflowWrap: 'anywhere', mb: 1 }}>
            {item.folder}
          </Typography>
        )}
        {item.notes.map((n, i) => (
          <Note key={i} note={n} />
        ))}
        <Typography variant="caption" color="text.secondary">
          First seen {when(item.since)} · Last tried {when(item.last_tried)}
        </Typography>
      </CardContent>
      {!waits && canHide && (
        <CardActions>
          <Button disabled={busy} onClick={() => void hide()}>
            Hide
          </Button>
        </CardActions>
      )}
    </Card>
  );
}
