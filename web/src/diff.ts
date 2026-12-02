type DiffLineKind = 'file' | 'meta' | 'hunk' | 'add' | 'del' | 'context' | 'note'

export interface DiffLine {
  kind: DiffLineKind
  oldNo: number | null
  newNo: number | null
  text: string
}

const HUNK_RE = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/

/**
 * Split a unified git patch into renderable lines with old/new line numbers.
 * Header lines are recognized only outside a hunk: an added line whose content
 * starts with `++` is valid patch content, not a `+++ b/file` header.
 */
export function parseDiff(patch: string): DiffLine[] {
  const lines: DiffLine[] = []
  let inHunk = false
  let oldNo = 0
  let newNo = 0

  for (const text of patch.split('\n')) {
    if (text.startsWith('diff --git ')) {
      inHunk = false
      lines.push({ kind: 'file', oldNo: null, newNo: null, text })
      continue
    }
    if (!inHunk) {
      if (text.startsWith('--- ') || text.startsWith('+++ ')) {
        lines.push({ kind: 'meta', oldNo: null, newNo: null, text })
        continue
      }
      if (text.startsWith('@@')) {
        const m = HUNK_RE.exec(text)
        inHunk = true
        oldNo = m ? Number(m[1]) : 0
        newNo = m ? Number(m[2]) : 0
        lines.push({ kind: 'hunk', oldNo: null, newNo: null, text })
        continue
      }
      lines.push({ kind: 'meta', oldNo: null, newNo: null, text })
      continue
    }
    if (text.startsWith('@@')) {
      const m = HUNK_RE.exec(text)
      oldNo = m ? Number(m[1]) : 0
      newNo = m ? Number(m[2]) : 0
      lines.push({ kind: 'hunk', oldNo: null, newNo: null, text })
      continue
    }
    if (text.startsWith('+')) {
      lines.push({ kind: 'add', oldNo: null, newNo: newNo++, text })
      continue
    }
    if (text.startsWith('-')) {
      lines.push({ kind: 'del', oldNo: oldNo++, newNo: null, text })
      continue
    }
    if (text.startsWith('\\')) {
      lines.push({ kind: 'note', oldNo: null, newNo: null, text })
      continue
    }
    if (text.startsWith(' ')) {
      lines.push({ kind: 'context', oldNo: oldNo++, newNo: newNo++, text })
      continue
    }
    // An empty trailing line from the split, or malformed content.
    lines.push({ kind: 'meta', oldNo: null, newNo: null, text })
  }
  // split('\n') yields a trailing empty element for patches that end in a
  // newline; drop it rather than render a blank numbered row.
  if (lines.length > 0 && lines[lines.length - 1].text === '') lines.pop()
  return lines
}
