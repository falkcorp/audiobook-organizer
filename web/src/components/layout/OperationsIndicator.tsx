// file: web/src/components/layout/OperationsIndicator.tsx
// guid: 3b4c5d6e-7f8a-9b0c-1d2e-3f4a5b6c7d8e

import { useBooksRowActions } from '../../modules/books/layout/useBooksRowActions';
import { BooksOperationDetails } from '../../modules/books/layout/OperationDetails';
import { booksRunStatus, useBooksOperationsFeed } from '../../modules/books/layout/operationsFeed';
import { cancelOperation } from '../../services/api';
import { OperationActivityPanel } from '../OperationActivityPanel';
import { operationDisplayName } from './operationsFormat';
import { OperationsIndicatorFrame, type OperationResult, type OperationsFrameRow } from '@mediacore/shell';
import { describeApplyResult, isBatchApplyRun, parseApplyResult } from '../../utils/applyResult';
import { pagePaths } from '../../lib/pagePaths';

/** A finished bulk apply shows what it applied, not a bare "success": a run that applied nothing is a warning. */
export function booksResultOf(op: OperationsFrameRow & { kind?: string }): OperationResult | null {
  if (op.group || op.status !== 'completed' || !isBatchApplyRun(op)) return null;
  const r = parseApplyResult(op.message);
  if (!r) return null;
  return {
    label: `applied ${r.applied}/${r.total}`,
    tone: r.applied === 0 && r.total > 0 ? 'warning' : 'success',
    detail: describeApplyResult(r),
  };
}

/** The operations bell bound to the legacy store, the books op labels, cancel, the activity panel and the Review/Undo row actions; F9-03 re-points importers to the shell and deletes this file. */
export function OperationsIndicator() {
  const rowActions = useBooksRowActions();
  return (
    <OperationsIndicatorFrame
      useFeed={useBooksOperationsFeed}
      status={booksRunStatus}
      nameOf={operationDisplayName}
      onCancel={cancelOperation}
      renderActivity={(target) => (
        <OperationActivityPanel operationId={target.id} memberIds={target.memberIds} />
      )}
      renderDetails={(op) => <BooksOperationDetails op={op} />}
      rowActions={rowActions}
      resultOf={booksResultOf}
      allOperationsPath={pagePaths.operations}
      activityPath={pagePaths.activity}
    />
  );
}
