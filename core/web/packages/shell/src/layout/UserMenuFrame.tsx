// file: core/web/packages/shell/src/layout/UserMenuFrame.tsx
// guid: 6a2e9d47-8b13-4c50-a7f1-e0d4c8b3f592

// The audiobook-free user menu (F9-02): the account chip, its menu, and the
// profile and password dialogs, over the shell's auth shape (status, user,
// logout, refresh). The two server calls are props, so the frame names no
// route. The shell's UserMenu (layout/UserMenu.tsx) binds them to core's
// PATCH /me and PUT /me/password; ABO's web/src/components/layout/UserMenu.tsx
// binds the legacy auth context and its own calls until F9-03 deletes it.

import { useState } from 'react';
import { Link as RouterLink, useNavigate } from 'react-router';
import {
  Avatar,
  Box,
  Button,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  ListItemIcon,
  Menu,
  MenuItem,
  Stack,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import AccountCircleIcon from '@mui/icons-material/AccountCircle';
import LockIcon from '@mui/icons-material/Lock';
import LogoutIcon from '@mui/icons-material/Logout';
import PersonIcon from '@mui/icons-material/Person';
import { errorMessage } from '../api/problems';
import type { AuthState } from '../contracts';
import type { Icon } from '../types';

type DialogMode = 'profile' | 'password' | null;

/** A link in the menu: a page about the signed-in user. */
export interface UserMenuItem {
  key: string;
  label: string;
  href: string;
  icon?: Icon;
}

export interface UserMenuFrameProps {
  /** Pages listed first in the menu. */
  items?: readonly UserMenuItem[];
  /** The shell's useAuth() value, or anything with its status, user, logout and refresh. */
  auth: Pick<AuthState, 'status' | 'user' | 'logout' | 'refresh'>;
  /** Saves the signed-in user's email; the frame refreshes `auth` after it resolves. */
  onSaveProfile?: (email: string) => Promise<unknown>;
  /** Each save is optional: without it the menu hides that entry (a host with no such route, or an account with no password to change). */
  onChangePassword?: (currentPassword: string, newPassword: string) => Promise<void>;
  /**
   * A new password shorter than this is refused before onChangePassword runs.
   * Unset (the shell's UserMenu), the server decides and its refusal is shown:
   * core's minimum (core.auth.password.min_length) is an operator setting that
   * no route exposes to the signed-in user, so a client copy goes stale when an
   * operator changes it.
   */
  minPasswordLength?: number;
}

export function UserMenuFrame({ auth, items = [], onSaveProfile, onChangePassword, minPasswordLength }: UserMenuFrameProps) {
  const navigate = useNavigate();
  const [anchorEl, setAnchorEl] = useState<HTMLElement | null>(null);
  const [dialogMode, setDialogMode] = useState<DialogMode>(null);

  // Profile form state
  const [email, setEmail] = useState('');
  const [profileError, setProfileError] = useState('');
  const [profileSaving, setProfileSaving] = useState(false);

  // Password form state
  const [currentPassword, setCurrentPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [passwordError, setPasswordError] = useState('');
  const [passwordSaving, setPasswordSaving] = useState(false);

  if (auth.status !== 'authenticated' || !auth.user) return null;

  const username = auth.user.username;
  const initials = username.slice(0, 2).toUpperCase();

  const openMenu = (e: React.MouseEvent<HTMLElement>) => setAnchorEl(e.currentTarget);
  const closeMenu = () => setAnchorEl(null);

  const openDialog = (mode: DialogMode) => {
    closeMenu();
    if (mode === 'profile') {
      setEmail(auth.user?.email ?? '');
      setProfileError('');
    }
    if (mode === 'password') {
      clearPasswords();
      setPasswordError('');
    }
    setDialogMode(mode);
  };

  // The three passwords live in state only while the dialog is open: closing it,
  // by Cancel, Escape, a click outside or a successful save, drops them.
  const clearPasswords = () => {
    setCurrentPassword('');
    setNewPassword('');
    setConfirmPassword('');
  };

  const closeDialog = () => {
    clearPasswords();
    setDialogMode(null);
  };

  const handleLogout = async () => {
    closeMenu();
    try {
      await auth.logout();
    } finally {
      navigate('/login');
    }
  };

  const saveProfile = async () => {
    // One submit, one PATCH, as for the password: Enter in the email field is
    // not gated by the Save button's disabled state.
    if (profileSaving) return;
    setProfileError('');
    if (!email.trim()) {
      setProfileError('Email is required');
      return;
    }
    setProfileSaving(true);
    try {
      await onSaveProfile?.(email.trim());
      // refresh() re-fetches the user from the server, so the displayed email
      // is the saved one, not a locally patched copy.
      await auth.refresh();
      closeDialog();
    } catch (e: unknown) {
      setProfileError(errorMessage(e));
    } finally {
      setProfileSaving(false);
    }
  };

  const savePassword = async () => {
    // One submit, one PUT: Enter in the confirmation field is not gated by the
    // Save button's disabled state, so a second Enter while the first save is
    // in flight must not send another.
    if (passwordSaving) return;
    setPasswordError('');
    if (minPasswordLength !== undefined && newPassword.length < minPasswordLength) {
      setPasswordError(`New password must be at least ${minPasswordLength} characters`);
      return;
    }
    if (newPassword !== confirmPassword) {
      setPasswordError('Passwords do not match');
      return;
    }
    setPasswordSaving(true);
    try {
      await onChangePassword?.(currentPassword, newPassword);
      closeDialog();
    } catch (e: unknown) {
      setPasswordError(errorMessage(e));
    } finally {
      setPasswordSaving(false);
    }
  };

  return (
    <>
      <Tooltip title={username}>
        <Chip
          avatar={<Avatar sx={{ bgcolor: 'primary.dark' }}>{initials}</Avatar>}
          label={username}
          onClick={openMenu}
          sx={{
            color: 'inherit',
            borderColor: 'rgba(255,255,255,0.4)',
            cursor: 'pointer',
            '&:hover': { borderColor: 'rgba(255,255,255,0.8)' },
          }}
          variant="outlined"
        />
      </Tooltip>

      <Menu
        anchorEl={anchorEl}
        open={Boolean(anchorEl)}
        onClose={closeMenu}
        transformOrigin={{ horizontal: 'right', vertical: 'top' }}
        anchorOrigin={{ horizontal: 'right', vertical: 'bottom' }}
        slotProps={{ paper: { sx: { minWidth: 200, mt: 0.5 } } }}
      >
        <Box sx={{ px: 2, py: 1 }}>
          <Typography variant="subtitle2">{username}</Typography>
          <Typography
            variant="caption"
            sx={{
              color: 'text.secondary',
            }}
          >
            {auth.user.email || 'No email set'}
          </Typography>
        </Box>
        <Divider />
        {items.map(({ key, label, href, icon: ItemIcon = AccountCircleIcon }) => (
          <MenuItem key={key} component={RouterLink} to={href} onClick={closeMenu}>
            <ListItemIcon>
              <ItemIcon fontSize="small" />
            </ListItemIcon>
            {label}
          </MenuItem>
        ))}
        {items.length > 0 && <Divider />}
        {onSaveProfile && (
        <MenuItem onClick={() => openDialog('profile')}>
          <ListItemIcon>
            <PersonIcon fontSize="small" />
          </ListItemIcon>
          Change email
        </MenuItem>
        )}
        {onChangePassword && (
        <MenuItem onClick={() => openDialog('password')}>
          <ListItemIcon>
            <LockIcon fontSize="small" />
          </ListItemIcon>
          Change password
        </MenuItem>
        )}
        {(onSaveProfile || onChangePassword) && <Divider />}
        <MenuItem
          onClick={() => {
            void handleLogout();
          }}
        >
          <ListItemIcon>
            <LogoutIcon fontSize="small" />
          </ListItemIcon>
          Logout
        </MenuItem>
      </Menu>

      {/* Profile dialog */}
      <Dialog open={dialogMode === 'profile'} onClose={closeDialog} maxWidth="xs" fullWidth>
        <DialogTitle>
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
            }}
          >
            <AccountCircleIcon />
            <span>Change email</span>
          </Stack>
        </DialogTitle>
        <DialogContent>
          <Stack spacing={2} sx={{ mt: 1 }}>
            <TextField label="Username" value={username} disabled fullWidth size="small" />
            <TextField
              label="Email"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              fullWidth
              size="small"
              type="email"
              autoFocus
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !profileSaving) void saveProfile();
              }}
            />
            {profileError && (
              <Typography variant="body2" color="error">
                {profileError}
              </Typography>
            )}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button onClick={closeDialog}>Cancel</Button>
          <Button variant="contained" onClick={() => void saveProfile()} disabled={profileSaving}>
            {profileSaving ? 'Saving…' : 'Save'}
          </Button>
        </DialogActions>
      </Dialog>

      {/* Change password dialog */}
      <Dialog open={dialogMode === 'password'} onClose={closeDialog} maxWidth="xs" fullWidth>
        <DialogTitle>
          <Stack
            direction="row"
            spacing={1}
            sx={{
              alignItems: 'center',
            }}
          >
            <LockIcon />
            <span>Change password</span>
          </Stack>
        </DialogTitle>
        <DialogContent>
          <Stack spacing={2} sx={{ mt: 1 }}>
            <TextField
              label="Current password"
              value={currentPassword}
              onChange={(e) => setCurrentPassword(e.target.value)}
              fullWidth
              size="small"
              type="password"
              autoFocus
            />
            <TextField
              label="New password"
              value={newPassword}
              onChange={(e) => setNewPassword(e.target.value)}
              fullWidth
              size="small"
              type="password"
            />
            <TextField
              label="Confirm new password"
              value={confirmPassword}
              onChange={(e) => setConfirmPassword(e.target.value)}
              fullWidth
              size="small"
              type="password"
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !passwordSaving) void savePassword();
              }}
            />
            {passwordError && (
              <Typography variant="body2" color="error">
                {passwordError}
              </Typography>
            )}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button onClick={closeDialog}>Cancel</Button>
          <Button variant="contained" onClick={() => void savePassword()} disabled={passwordSaving}>
            {passwordSaving ? 'Saving…' : 'Save'}
          </Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
