import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import { parseDiff } from '../diff.ts'
import { DiffView } from './DiffView.tsx'

const PATCH = [
  'diff --git a/a.txt b/a.txt',
  'index 1111111..2222222 100644',
  '--- a/a.txt',
  '+++ b/a.txt',
  '@@ -1,2 +1,3 @@',
  ' keep',
  '-old',
  '+new',
  '+extra',
  '\\ No newline at end of file',
].join('\n')

describe('parseDiff', () => {
  it('classifies headers, hunks and content with old/new line numbers', () => {
    const lines = parseDiff(PATCH)
    expect(lines.map((line) => line.kind)).toEqual([
      'file',
      'meta',
      'meta',
      'meta',
      'hunk',
      'context',
      'del',
      'add',
      'add',
      'note',
    ])
    expect(lines[5]).toMatchObject({ oldNo: 1, newNo: 1 })
    expect(lines[6]).toMatchObject({ oldNo: 2, newNo: null })
    expect(lines[7]).toMatchObject({ oldNo: null, newNo: 2 })
    expect(lines[8]).toMatchObject({ oldNo: null, newNo: 3 })
  })

  it('treats a +++ content line inside a hunk as an addition', () => {
    const lines = parseDiff(['@@ -0,0 +1 @@', '+++ not a header'].join('\n'))
    expect(lines[1]).toMatchObject({ kind: 'add', newNo: 1, text: '+++ not a header' })
  })
})

describe('DiffView', () => {
  it('renders the patch and the truncation notice', () => {
    render(<DiffView patch={PATCH} truncated />)
    expect(screen.getByRole('table', { name: 'Diff viewer' })).toBeTruthy()
    expect(screen.getByText('+new')).toBeTruthy()
    expect(screen.getByText('-old')).toBeTruthy()
    expect(screen.getByText('The diff is large; the rest was truncated.')).toBeTruthy()
  })

  it('omits the truncation notice for a complete patch', () => {
    render(<DiffView patch={PATCH} />)
    expect(screen.queryByText('The diff is large; the rest was truncated.')).toBeNull()
  })
})
