// file: web/src/components/library/ShowExplicitSwitch.tsx
// guid: 6a0fdf5f-2b61-4a94-aee8-2fbb5818c574

import { FormControlLabel, Switch } from '@mui/material';
import { useContentPreferences } from '../../hooks/useContentPreferences';
import { useToast } from '../toast/ToastProvider';

export interface ShowExplicitSwitchProps {
  /** Called after the switch changed, so the list can reload. */
  onChanged?: () => void;
}

/**
 * The caller's own "Show explicit content" switch. Hidden for the owner, who
 * sees every book anyway, for a user the owner has not allowed explicit
 * content (they cannot turn it on), and until the preference has loaded.
 */
export const ShowExplicitSwitch = ({ onChanged }: ShowExplicitSwitchProps) => {
  const { prefs, setShowExplicit } = useContentPreferences();
  const { toast } = useToast();
  if (!prefs || prefs.sees_everything || !prefs.explicit_allowed) return null;
  return (
    <FormControlLabel
      control={
        <Switch
          size="small"
          checked={prefs.show_explicit}
          onChange={(_, on) => {
            setShowExplicit(on)
              .then(() => onChanged?.())
              .catch((err: unknown) =>
                toast(
                  `Could not save: ${err instanceof Error ? err.message : String(err)}`,
                  'error'
                )
              );
          }}
        />
      }
      label="Show explicit content"
    />
  );
};
