// file: web/src/utils/runSummary.ts
// guid: 1881d1bf-bc47-473b-8470-09b23bcf9036

/**
 * The prefix core puts before a finished run's summary in its status line
 * (tasks.SummaryPrefix in core/tasks/summary.go). Any other status line on a
 * completed run is the last item or phase it reported, not what it did.
 */
export const RUN_SUMMARY_PREFIX = 'complete: ';

/**
 * What a finished run did, from its final status line: "No update found
 * (running v0.235.66)". Null when the line is not a summary.
 */
export function runSummaryOf(message: string | null | undefined): string | null {
  if (!message || !message.startsWith(RUN_SUMMARY_PREFIX)) return null;
  const text = message.slice(RUN_SUMMARY_PREFIX.length).trim();
  if (!text) return null;
  return text.charAt(0).toUpperCase() + text.slice(1);
}
