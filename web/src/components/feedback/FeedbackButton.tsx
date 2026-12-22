// file: web/src/components/feedback/FeedbackButton.tsx
// guid: 6718b77b-b57a-425b-b965-f9df9ca563f9

import { useState } from 'react';
import { useLocation } from 'react-router';
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  IconButton,
  Stack,
  TextField,
  ToggleButton,
  ToggleButtonGroup,
  Tooltip,
  Typography,
} from '@mui/material';
import FeedbackOutlinedIcon from '@mui/icons-material/FeedbackOutlined';
import { useOptionalAuth } from '../../contexts/AuthContext';
import { sendFeedback, type FeedbackKind } from '../../services/feedbackApi';
import { useToast } from '../toast/ToastProvider';
import { emptyDraft, loadDraft, saveDraft } from './feedbackDraft';

/** The server's limit (feedback.MaxMessageRunes), counted here in characters too. */
const MAX_MESSAGE = 5000;

const PLACEHOLDER: Record<FeedbackKind, string> = {
  problem: 'What went wrong, and what were you doing?',
  idea: 'What would you like to see?',
  question: 'What would you like to know?',
};

/**
 * The form. What is typed is kept in this browser until the server says it has
 * stored it, so closing the form, a failed send, a sign-out or a reload loses
 * nothing.
 */
function FeedbackDialog({ userId, page, onClose }: { userId: string; page: string; onClose: () => void }) {
  const { toast } = useToast();
  const [draft, setDraft] = useState(() => loadDraft(userId));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const change = (part: { kind?: FeedbackKind; message?: string }) => {
    const next = { ...draft, ...part };
    setDraft(next);
    saveDraft(userId, next);
  };

  const length = [...draft.message.trim()].length;
  const canSend = length > 0 && length <= MAX_MESSAGE && !sending;

  const send = async () => {
    setSending(true);
    setError(null);
    try {
      await sendFeedback({ client_id: draft.id, kind: draft.kind, message: draft.message, page });
      saveDraft(userId, emptyDraft());
      toast('Thanks! Your feedback was received.', 'success');
      onClose();
    } catch (e) {
      const why = e instanceof Error && e.message ? ` (${e.message})` : '';
      setError(`Your feedback was not sent${why}. What you wrote is kept here, so you can try again.`);
      setSending(false);
    }
  };

  return (
    <Dialog open onClose={sending ? undefined : onClose} fullWidth maxWidth="sm" aria-labelledby="feedback-title">
      <DialogTitle id="feedback-title">Send feedback</DialogTitle>
      <DialogContent>
        <Stack spacing={2}>
          <ToggleButtonGroup
            exclusive
            fullWidth
            size="small"
            aria-label="Kind of feedback"
            value={draft.kind}
            disabled={sending}
            onChange={(_, kind: FeedbackKind | null) => kind && change({ kind })}
          >
            <ToggleButton value="problem">Problem</ToggleButton>
            <ToggleButton value="idea">Idea</ToggleButton>
            <ToggleButton value="question">Question</ToggleButton>
          </ToggleButtonGroup>
          <TextField
            autoFocus
            multiline
            minRows={5}
            maxRows={14}
            label="Your message"
            placeholder={PLACEHOLDER[draft.kind]}
            value={draft.message}
            disabled={sending}
            error={length > MAX_MESSAGE}
            helperText={length > MAX_MESSAGE - 500 ? `${length} of ${MAX_MESSAGE} characters` : undefined}
            onChange={(e) => change({ message: e.target.value })}
          />
          <Typography variant="body2" color="text.secondary">
            This goes privately to the person who runs this server, with your username, the page you are on and your
            browser type.
          </Typography>
          {error && <Alert severity="error">{error}</Alert>}
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={sending}>
          Close
        </Button>
        <Button variant="contained" onClick={() => void send()} disabled={!canSend}>
          {sending ? 'Sending…' : 'Send'}
        </Button>
      </DialogActions>
    </Dialog>
  );
}

/** The top-bar button that opens the feedback form, for every signed-in user. */
export function FeedbackButton() {
  const auth = useOptionalAuth();
  const { pathname, search } = useLocation();
  const [open, setOpen] = useState(false);

  return (
    <>
      <Tooltip title="Send feedback">
        <IconButton color="inherit" aria-label="send feedback" onClick={() => setOpen(true)}>
          <FeedbackOutlinedIcon />
        </IconButton>
      </Tooltip>
      {open && (
        <FeedbackDialog userId={auth?.user?.id ?? ''} page={pathname + search} onClose={() => setOpen(false)} />
      )}
    </>
  );
}
