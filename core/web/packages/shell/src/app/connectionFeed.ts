// file: core/web/packages/shell/src/app/connectionFeed.ts
// guid: 2e092034-b184-4a82-982c-0f85b223aca4

import { createContext, useContext } from 'react';
import type { StreamState } from '../contracts';
import type { ConnectionFeed } from '../layout/TopBarFrame';

/** A ConnectionFeed the realtime provider writes and the top bar's connection chip reads. */
export interface ConnectionFeedSink extends ConnectionFeed {
  set(state: StreamState): void;
}

/**
 * One feed per shell: the stream's last link state, starting `open`, fanned out
 * to subscribers on each change. `subscribe` is a stable method of this one
 * object, as TopBarFrame requires.
 */
export function createConnectionFeed(): ConnectionFeedSink {
  let state: StreamState = 'open';
  const subscribers = new Set<(state: StreamState) => void>();
  return {
    subscribe(onState) {
      subscribers.add(onState);
      return () => {
        subscribers.delete(onState);
      };
    },
    set(next) {
      if (next === state) return;
      state = next;
      for (const fn of [...subscribers]) fn(next);
    },
  };
}

export const ConnectionFeedContext = createContext<ConnectionFeedSink | null>(null);

/** The shell's connection feed, or undefined outside ShellFrame (the top bar then shows no chip). */
export function useConnectionFeed(): ConnectionFeed | undefined {
  return useContext(ConnectionFeedContext) ?? undefined;
}
