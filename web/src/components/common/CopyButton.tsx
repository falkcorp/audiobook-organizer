// file: web/src/components/common/CopyButton.tsx
// guid: 41db2d08-769d-43c5-9c59-4f9645c5afb3

import { useState } from 'react';
import { Button } from '@mui/material';

/** A copy button that never touches storage; a refused clipboard just leaves the label alone. */
export function CopyButton({ label, value }: { label: string; value: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <Button
      size="small"
      variant="outlined"
      sx={{ ml: 1 }}
      aria-label={label}
      onClick={() => {
        navigator.clipboard
          ?.writeText(value)
          .then(() => setCopied(true))
          .catch(() => undefined);
      }}
    >
      {copied ? 'Copied' : 'Copy'}
    </Button>
  );
}
