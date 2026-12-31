// file: web/src/components/settings/APIKeysTab.tsx
// guid: f6a7b8c9-d0e1-2345-fabc-456789012345
import { useState, useEffect, useRef } from 'react';
import {
  Box,
  Stack,
  Typography,
  Alert,
  Button,
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  TextField,
  Chip,
  CircularProgress,
  FormControlLabel,
  Switch,
  FormGroup,
  Checkbox,
  Select,
  InputLabel,
  MenuItem,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tooltip,
  IconButton,
  Paper,
  FormControl as MuiFormControl,
} from '@mui/material';
import {
  VpnKey as VpnKeyIcon,
  Add as AddIcon,
  Delete as DeleteIcon,
  ContentCopy as ContentCopyIcon,
  CheckBox as CheckBoxIcon,
  CheckBoxOutlineBlank as CheckBoxOutlineBlankIcon,
} from '@mui/icons-material';
import * as api from '../../services/api';
import {
  API_KEY_CUSTOM_EXPIRY,
  API_KEY_EXPIRY_OPTIONS,
  customExpiryBounds,
  customExpiryDays,
  expiryAfterDays,
  formatKeyExpiry,
} from '@mediacore/api-client';
import { API_KEY_DESCRIPTION_MAX_CHARS } from '../../utils/apiKeyDescription';
import { AI_KEY_PRESETS, API_KEY_ATOM_SCOPES } from '../../utils/apiKeyScopes';

function relativeTime(dateStr: string): string {
  const date = new Date(dateStr);
  const days = Math.floor((Date.now() - date.getTime()) / 86400000);
  if (days === 0) return 'Today';
  if (days === 1) return 'Yesterday';
  if (days < 30) return `${days}d ago`;
  if (days < 365) return `${Math.floor(days / 30)}mo ago`;
  return `${Math.floor(days / 365)}y ago`;
}

function statusChip(status: string) {
  const colors: Record<string, 'success' | 'warning' | 'error' | 'default'> = {
    active: 'success',
    inactive: 'warning',
    needs_confirmation: 'warning',
    revoked: 'error',
  };
  return (
    <Chip
      label={status.replace('_', ' ')}
      color={colors[status] ?? 'default'}
      size="small"
      sx={{ textTransform: 'capitalize' }}
    />
  );
}

const KIND_LABELS: Record<api.APIKeyKind, string> = {
  personal: 'Personal',
  ai: 'AI app',
  bootstrap: 'Automatic admin',
  startup: 'Start-up read-only',
  imported: 'Older key',
};

const KIND_PREFIXES: Record<api.APIKeyKind, string> = {
  personal: 'mck_',
  ai: 'mcp_',
  bootstrap: 'mca_',
  startup: 'mcr_',
  imported: 'abk_',
};

const KINDS = Object.keys(KIND_LABELS) as api.APIKeyKind[];

/** One switch per kind of key, for whoever may read and change core's settings. */
function BlockKinds() {
  const [blocked, setBlocked] = useState<Record<api.APIKeyKind, boolean> | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    api.getBlockedKeyKinds().then(
      (b) => live && setBlocked(b),
      () => undefined // not allowed to see them: no switches
    );
    return () => {
      live = false;
    };
  }, []);

  if (!blocked) return null;

  const change = async (kind: api.APIKeyKind, on: boolean) => {
    if (
      on &&
      !window.confirm(
        `Block every ${KIND_LABELS[kind]} key (${KIND_PREFIXES[kind]})? They stop working at once, until you switch this off.`
      )
    )
      return;
    setSaving(true);
    setError(null);
    try {
      await api.setKeyKindBlocked(kind, on);
      setBlocked((b) => b && { ...b, [kind]: on });
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to change the switch');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Box sx={{ mb: 2 }}>
      <Typography variant="body2" sx={{ color: 'text.secondary' }}>
        Block every key of a type
      </Typography>
      <Stack direction="row" useFlexGap sx={{ flexWrap: 'wrap', columnGap: 2 }}>
        {KINDS.map((kind) => (
          <FormControlLabel
            key={kind}
            control={
              <Switch
                size="small"
                color="error"
                checked={blocked[kind]}
                disabled={saving}
                onChange={(e) => void change(kind, e.target.checked)}
              />
            }
            label={
              <Typography variant="body2">
                {KIND_LABELS[kind]} ({KIND_PREFIXES[kind]})
              </Typography>
            }
          />
        ))}
      </Stack>
      {error && <Alert severity="error">{error}</Alert>}
    </Box>
  );
}

function hasExpired(k: api.APIKey): boolean {
  return k.status === 'expired' || (k.expires_at ? new Date(k.expires_at) < new Date() : false);
}

/** Expired or revoked: the key can never work again. */
function hasEnded(k: api.APIKey): boolean {
  return k.status === 'revoked' || hasExpired(k);
}

export function APIKeysTab() {
  const [keys, setKeys] = useState<api.APIKey[]>([]);
  const [loading, setLoading] = useState(true);
  const [showAll, setShowAll] = useState(false);
  const [showEnded, setShowEnded] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const [createOpen, setCreateOpen] = useState(false);
  const [newName, setNewName] = useState('');
  const [newDesc, setNewDesc] = useState('');
  const [newScopes, setNewScopes] = useState<string[]>([]);
  const [newExpires, setNewExpires] = useState<number | typeof API_KEY_CUSTOM_EXPIRY>(90);
  const [customDate, setCustomDate] = useState('');
  const [forAI, setForAI] = useState(false);
  const [creating, setCreating] = useState(false);
  const [createdToken, setCreatedToken] = useState<string | null>(null);
  const [createdNote, setCreatedNote] = useState<string | null>(null);
  const [createdExpiresAt, setCreatedExpiresAt] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  const timeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const isUnmountedRef = useRef(false);

  const fetchKeys = async (all: boolean) => {
    setLoading(true);
    setError(null);
    try {
      const data = await api.listAPIKeys(all);
      setKeys(data);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to load API keys');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    fetchKeys(showAll);
  }, [showAll]);

  // Cleanup timeouts on unmount
  useEffect(() => {
    return () => {
      isUnmountedRef.current = true;
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
        timeoutRef.current = null;
      }
    };
  }, []);

  // The lifetime the dialog will ask for, in days: a preset, or the custom
  // date's distance from today. Null while the custom date is unset or out
  // of range, which disables Create.
  const customBounds = customExpiryBounds();
  const expiryDays =
    newExpires === API_KEY_CUSTOM_EXPIRY ? customExpiryDays(customDate) : newExpires;
  const expiryPreview = expiryDays === null ? null : expiryAfterDays(expiryDays);

  const handleCreate = async () => {
    if (!newName.trim() || expiryDays === null) return;
    setCreating(true);
    try {
      const resp = await api.createAPIKey({
        name: newName,
        // One line, trimmed; blank sends none. Core refuses a line break or a
        // control character and a text over API_KEY_DESCRIPTION_MAX_CHARS.
        ...(newDesc.trim() ? { description: newDesc.trim() } : {}),
        scopes: newScopes,
        ...(forAI ? { kind: 'ai' as const } : {}),
        expires_in_days: expiryDays,
      });
      setCreatedToken(resp.token);
      setCreatedNote(resp.note ?? null);
      setCreatedExpiresAt(resp.expires_at ?? null);
      setCreateOpen(false);
      setNewName('');
      setNewDesc('');
      setNewScopes([]);
      setForAI(false);
      setNewExpires(90);
      setCustomDate('');
      fetchKeys(showAll);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to create API key');
    } finally {
      setCreating(false);
    }
  };

  const handleToggleStatus = async (key: api.APIKey) => {
    const next: 'active' | 'inactive' = key.status === 'active' ? 'inactive' : 'active';
    try {
      await api.updateAPIKeyStatus(key.id, next);
      fetchKeys(showAll);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to update status');
    }
  };

  const handleRevoke = async (key: api.APIKey) => {
    if (!window.confirm(`Permanently revoke "${key.name}"? This cannot be undone.`)) return;
    try {
      await api.revokeAPIKey(key.id);
      fetchKeys(showAll);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to revoke key');
    }
  };

  const copyToken = () => {
    if (!createdToken) return;
    navigator.clipboard.writeText(createdToken).then(() => {
      setCopied(true);
      // Clear any existing timeout
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
      }
      // Schedule reset with cleanup protection; clear token from state after confirmation (FE-7).
      timeoutRef.current = setTimeout(() => {
        if (!isUnmountedRef.current) {
          setCopied(false);
          setCreatedToken(null);
        }
        timeoutRef.current = null;
      }, 2000);
    });
  };

  const endedCount = keys.filter(hasEnded).length;
  const shown = showEnded ? keys : keys.filter((k) => !hasEnded(k));

  return (
    <Box>
      <Stack
        direction="row"
        sx={{
          alignItems: 'center',
          justifyContent: 'space-between',
          mb: 2,
        }}
      >
        <Typography variant="h6">
          <VpnKeyIcon sx={{ mr: 1, verticalAlign: 'middle' }} />
          API Keys
        </Typography>
        <Stack
          direction="row"
          spacing={1}
          sx={{
            alignItems: 'center',
          }}
        >
          <FormControlLabel
            control={
              <Switch
                checked={showAll}
                onChange={(e) => setShowAll(e.target.checked)}
                size="small"
              />
            }
            label="All Keys"
          />
          {(endedCount > 0 || showEnded) && (
            <FormControlLabel
              control={
                <Switch
                  checked={showEnded}
                  onChange={(e) => setShowEnded(e.target.checked)}
                  size="small"
                />
              }
              label={`Show expired and revoked (${endedCount})`}
            />
          )}
          <Button variant="contained" startIcon={<AddIcon />} onClick={() => setCreateOpen(true)}>
            Create API Key
          </Button>
        </Stack>
      </Stack>

      {error && (
        <Alert severity="error" sx={{ mb: 2 }} onClose={() => setError(null)}>
          {error}
        </Alert>
      )}

      {showAll && <BlockKinds />}

      {loading ? (
        <CircularProgress />
      ) : (
        <TableContainer component={Paper} variant="outlined">
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Name</TableCell>
                <TableCell>Type</TableCell>
                <TableCell>Identifier</TableCell>
                <TableCell>Scopes</TableCell>
                <TableCell>Status</TableCell>
                <TableCell>Last Used</TableCell>
                <TableCell>Expires</TableCell>
                <TableCell>Age</TableCell>
                {showAll && <TableCell>User</TableCell>}
                <TableCell align="right">Actions</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {shown.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={showAll ? 10 : 9} align="center">
                    <Typography
                      variant="body2"
                      sx={{
                        color: 'text.secondary',
                      }}
                    >
                      {keys.length === 0 ? 'No API keys yet' : 'No active API keys'}
                    </Typography>
                  </TableCell>
                </TableRow>
              ) : (
                shown.map((k) => {
                  const age = Math.floor(
                    (Date.now() - new Date(k.created_at).getTime()) / 86400000
                  );
                  const neverUsed = k.never_used;
                  const staleUsage =
                    !neverUsed && k.days_since_last_use != null && k.days_since_last_use > 365;
                  const warnUsage =
                    !neverUsed && k.days_since_last_use != null && k.days_since_last_use > 30;
                  const expired = hasExpired(k);
                  const ended = hasEnded(k);
                  const expiringSoon =
                    k.expires_at && !expired
                      ? new Date(k.expires_at).getTime() - Date.now() < 14 * 86400000
                      : false;

                  return (
                    <TableRow
                      key={k.id}
                      sx={[
                        ended
                          ? {
                              opacity: 0.5,
                            }
                          : {
                              opacity: 1,
                            },
                      ]}
                    >
                      <TableCell>
                        <Tooltip title={k.description || ''} placement="top">
                          <Typography
                            variant="body2"
                            sx={{
                              fontWeight: 500,
                            }}
                          >
                            {k.name}
                          </Typography>
                        </Tooltip>
                      </TableCell>
                      <TableCell>
                        {k.kind && <Typography variant="caption">{KIND_LABELS[k.kind]}</Typography>}
                      </TableCell>
                      <TableCell>
                        <Typography
                          variant="caption"
                          sx={{
                            fontFamily: 'monospace',
                            color: 'text.secondary',
                          }}
                        >
                          {k.identifier}
                        </Typography>
                      </TableCell>
                      <TableCell>
                        <Stack
                          direction="row"
                          spacing={0.5}
                          sx={{
                            flexWrap: 'wrap',
                          }}
                        >
                          {(k.scopes ?? []).map((s) => (
                            <Chip key={s} label={s} size="small" variant="outlined" />
                          ))}
                          {(k.scopes ?? []).length === 0 && (
                            <Typography
                              variant="caption"
                              sx={{
                                color: 'text.secondary',
                              }}
                            >
                              none
                            </Typography>
                          )}
                        </Stack>
                      </TableCell>
                      <TableCell>
                        {statusChip(expired && k.status !== 'revoked' ? 'expired' : k.status)}
                      </TableCell>
                      <TableCell>
                        {neverUsed ? (
                          <Chip label="Never" color="warning" size="small" />
                        ) : (
                          <Tooltip
                            title={k.last_used_at ? new Date(k.last_used_at).toLocaleString() : ''}
                          >
                            <Chip
                              label={k.last_used_at ? relativeTime(k.last_used_at) : '—'}
                              color={staleUsage ? 'error' : warnUsage ? 'warning' : 'default'}
                              size="small"
                            />
                          </Tooltip>
                        )}
                      </TableCell>
                      <TableCell>
                        {k.expires_at ? (
                          <Tooltip title={new Date(k.expires_at).toLocaleString()}>
                            <Chip
                              label={formatKeyExpiry(k.expires_at)}
                              color={expired || expiringSoon ? 'error' : 'default'}
                              size="small"
                            />
                          </Tooltip>
                        ) : (
                          <Typography
                            variant="caption"
                            sx={{
                              color: 'text.secondary',
                            }}
                          >
                            Never
                          </Typography>
                        )}
                      </TableCell>
                      <TableCell>
                        <Typography variant="caption">{age}d</Typography>
                      </TableCell>
                      {showAll && (
                        <TableCell>
                          <Typography variant="caption">{k.username}</Typography>
                        </TableCell>
                      )}
                      <TableCell align="right">
                        <Stack
                          direction="row"
                          spacing={0.5}
                          sx={{
                            justifyContent: 'flex-end',
                          }}
                        >
                          {!ended && (
                            <Tooltip title={k.status === 'active' ? 'Deactivate' : 'Activate'}>
                              <IconButton size="small" onClick={() => handleToggleStatus(k)}>
                                {k.status === 'active' ? (
                                  <CheckBoxIcon fontSize="small" />
                                ) : (
                                  <CheckBoxOutlineBlankIcon fontSize="small" />
                                )}
                              </IconButton>
                            </Tooltip>
                          )}
                          {!ended && (
                            <Tooltip title="Revoke permanently">
                              <IconButton
                                size="small"
                                color="error"
                                onClick={() => handleRevoke(k)}
                              >
                                <DeleteIcon fontSize="small" />
                              </IconButton>
                            </Tooltip>
                          )}
                        </Stack>
                      </TableCell>
                    </TableRow>
                  );
                })
              )}
            </TableBody>
          </Table>
        </TableContainer>
      )}
      {/* Create API Key Dialog */}
      <Dialog open={createOpen} onClose={() => setCreateOpen(false)} maxWidth="sm" fullWidth>
        <DialogTitle>Create API Key</DialogTitle>
        <DialogContent>
          <Stack spacing={2} sx={{ mt: 1 }}>
            <TextField
              label="Name"
              required
              fullWidth
              value={newName}
              onChange={(e) => setNewName(e.target.value)}
            />
            <TextField
              label="Description"
              fullWidth
              value={newDesc}
              onChange={(e) => setNewDesc(e.target.value)}
              helperText="Optional. Shown when you hover the key's name."
              slotProps={{ htmlInput: { maxLength: API_KEY_DESCRIPTION_MAX_CHARS } }}
            />
            <Box>
              <Typography variant="body2" gutterBottom>
                Scopes
              </Typography>
              <Stack direction="row" spacing={1} useFlexGap sx={{ flexWrap: 'wrap', mb: 1 }}>
                {AI_KEY_PRESETS.map((p) => (
                  <Chip
                    key={p.label}
                    size="small"
                    label={p.label}
                    onClick={() => {
                      setNewScopes([...p.scopes]);
                      setNewExpires(90);
                      setForAI(true);
                    }}
                  />
                ))}
              </Stack>
              <FormControlLabel
                control={
                  <Switch
                    size="small"
                    checked={forAI}
                    onChange={(e) => setForAI(e.target.checked)}
                  />
                }
                label={<Typography variant="body2">For an AI app</Typography>}
              />
              <FormGroup>
                {API_KEY_ATOM_SCOPES.map((s) => (
                  <FormControlLabel
                    key={s}
                    control={
                      <Checkbox
                        checked={newScopes.includes(s)}
                        onChange={(e) => {
                          if (e.target.checked) setNewScopes((p) => [...p, s]);
                          else setNewScopes((p) => p.filter((x) => x !== s));
                        }}
                        size="small"
                      />
                    }
                    label={
                      <Typography
                        variant="caption"
                        sx={{
                          fontFamily: 'monospace',
                        }}
                      >
                        {s}
                      </Typography>
                    }
                  />
                ))}
              </FormGroup>
            </Box>
            <MuiFormControl fullWidth size="small">
              <InputLabel>Expires in</InputLabel>
              <Select
                label="Expires in"
                value={newExpires}
                onChange={(e) =>
                  setNewExpires(
                    e.target.value === API_KEY_CUSTOM_EXPIRY
                      ? API_KEY_CUSTOM_EXPIRY
                      : Number(e.target.value)
                  )
                }
              >
                {API_KEY_EXPIRY_OPTIONS.map((o) => (
                  <MenuItem key={o.value} value={o.value}>
                    {o.label}
                  </MenuItem>
                ))}
                <MenuItem value={API_KEY_CUSTOM_EXPIRY}>Custom date</MenuItem>
              </Select>
            </MuiFormControl>
            {newExpires === API_KEY_CUSTOM_EXPIRY && (
              <TextField
                label="Expiry date"
                type="date"
                size="small"
                fullWidth
                value={customDate}
                onChange={(e) => setCustomDate(e.target.value)}
                error={customDate !== '' && expiryDays === null}
                helperText={
                  customDate !== '' && expiryDays === null
                    ? `Pick a date from ${customBounds.min} to ${customBounds.max}.`
                    : `From tomorrow up to 3 years from today (${customBounds.max}).`
                }
                slotProps={{
                  inputLabel: { shrink: true },
                  htmlInput: { min: customBounds.min, max: customBounds.max },
                }}
              />
            )}
            <Typography
              variant="body2"
              color="text.secondary"
              aria-live="polite"
              data-testid="api-key-expiry-preview"
            >
              {expiryPreview
                ? `Expires ${expiryPreview.toLocaleString()} (${formatKeyExpiry(expiryPreview.toISOString())}).`
                : 'Pick an expiry date.'}
            </Typography>
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setCreateOpen(false)}>Cancel</Button>
          <Button
            variant="contained"
            onClick={handleCreate}
            disabled={!newName.trim() || expiryDays === null || creating}
          >
            {creating ? 'Creating...' : 'Create'}
          </Button>
        </DialogActions>
      </Dialog>
      {/* One-time token display */}
      <Dialog open={!!createdToken} maxWidth="sm" fullWidth>
        <DialogTitle>API Key Created</DialogTitle>
        <DialogContent>
          <Alert severity="warning" sx={{ mb: 2 }}>
            Copy this token now. You will not be able to see it again.
          </Alert>
          {createdExpiresAt && (
            <Typography variant="body2" sx={{ mb: 1 }}>
              Expires {new Date(createdExpiresAt).toLocaleString()} (
              {formatKeyExpiry(createdExpiresAt)}).
            </Typography>
          )}
          {createdNote && (
            <Alert severity="info" sx={{ mb: 2 }}>
              {createdNote}
            </Alert>
          )}
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              gap: 1,
              bgcolor: 'action.hover',
              p: 1.5,
              borderRadius: 1,
            }}
          >
            <Typography
              sx={{
                fontFamily: 'monospace',
                fontSize: '0.8rem',
                wordBreak: 'break-all',
                flex: 1,
              }}
            >
              {createdToken}
            </Typography>
            <Tooltip title={copied ? 'Copied!' : 'Copy'}>
              <IconButton onClick={copyToken} size="small">
                <ContentCopyIcon fontSize="small" />
              </IconButton>
            </Tooltip>
          </Box>
        </DialogContent>
        <DialogActions>
          <Button
            variant="contained"
            onClick={() => {
              setCreatedToken(null);
              setCreatedNote(null);
              setCreatedExpiresAt(null);
              setCopied(false);
            }}
          >
            I've saved this, close
          </Button>
        </DialogActions>
      </Dialog>
    </Box>
  );
}
