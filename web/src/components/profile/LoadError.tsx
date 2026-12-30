// file: web/src/components/profile/LoadError.tsx
// guid: 3e9a5c71-6b2d-4f84-9d0e-c7a18b5f2e40

import { Alert, Button } from '@mui/material';

/** A failed load, with a way to ask again. */
export function LoadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <Alert
      severity="error"
      action={
        <Button color="inherit" size="small" onClick={onRetry}>
          Try again
        </Button>
      }
    >
      {message}
    </Alert>
  );
}
