import { memo } from 'react'
import { parseDiff } from '../diff.ts'
import { useTranslation } from '../i18n/index.ts'
import styles from './DiffView.module.css'

export interface DiffViewProps {
  patch: string
  /** The node capped the patch; the omitted part is not shown. */
  truncated?: boolean
}

/**
 * Read-only unified diff renderer: old/new line-number gutters, per-line
 * add/del coloring, and horizontal scrolling for long lines. The patch is
 * plain text from the node; React escapes it, so file content cannot inject
 * markup.
 */
export const DiffView = memo(function DiffView({ patch, truncated }: DiffViewProps) {
  const { t } = useTranslation('session')
  const lines = parseDiff(patch)

  return (
    <div className={styles.wrap}>
      {truncated && (
        <p className={styles.truncated} role="status">
          {t('worktree.diffTruncated')}
        </p>
      )}
      <div className={styles.diff} role="table" aria-label={t('worktree.diffViewer')}>
        {lines.map((line, index) => (
          <div key={index} className={styles.line} data-kind={line.kind} role="row">
            <span className={styles.lineNo} role="cell" aria-hidden="true">
              {line.oldNo ?? ''}
            </span>
            <span className={styles.lineNo} role="cell" aria-hidden="true">
              {line.newNo ?? ''}
            </span>
            <span className={styles.text} role="cell">
              {line.text}
            </span>
          </div>
        ))}
      </div>
    </div>
  )
})
