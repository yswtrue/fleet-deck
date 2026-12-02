/**
 * SessionView composer gating per session status.
 *
 * SessionView mixes a react-query session snapshot, react-query messages and
 * the app WebSocketContext. This test drives the composer through the states:
 * - `done`: the composer is enabled with the "continue the conversation" copy
 *   and sending the same send API lets the hub reopen the session;
 * - `running`: the composer steers the live turn (the node interrupts it) and
 *   a confirmed Stop calls the cancel API.
 */
import { describe, expect, it, vi, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { SessionView } from './SessionView.tsx'
import { WebSocketContext } from '../hooks/WebSocketContext.ts'
import type { SessionSnapshot } from '../apiClient.ts'
import type { SessionCommand } from '../gen/protocol/index.ts'

const fetchMock = vi.fn()
vi.stubGlobal('fetch', fetchMock)

afterEach(() => {
  fetchMock.mockReset()
})

const doneTask = {
  id: 't-1',
  workspace_id: 'w-1',
  title: 'Continuable task',
  status: 'done',
  agent_type: 'fake',
  session_id: 's-1',
  sort_order: 0,
  auto_start: true,
  created_at: '2026-09-28T00:00:00Z',
  updated_at: '2026-09-28T00:00:00Z',
}

function snapshotWith(
  status: SessionSnapshot['session']['status'],
  partial = '',
  thought = '',
  failure = ''
): SessionSnapshot {
  return {
    session: {
      id: 's-1',
      task_id: 't-1',
      node_id: 'n-1',
      agent_type: 'fake',
      status,
      external_session_id: 'ext-1',
      error: failure || undefined,
      workspace_path: '/tmp/w',
      created_at: '2026-09-28T00:00:00Z',
      updated_at: '2026-09-28T00:00:00Z',
    },
    task: { ...doneTask, status: 'done' },
    pending_input: '',
    partial_output: partial,
    partial_thought: thought,
    commands: [],
  } as unknown as SessionSnapshot
}

function renderView(
  sessionStatus: SessionSnapshot['session']['status'],
  opts: {
    pending?: string
    send?: () => Promise<Response>
    cancel?: () => Promise<Response>
    connected?: boolean
    messages?: unknown
    /** Overrides the messages response per call (deferred reads in tests). */
    messagesFetch?: () => Promise<Response>
    partial?: string
    thought?: string
    subtasks?: unknown[]
    failure?: string
    commands?: SessionCommand[]
    worktree?: { path: string; branch: string; base: string }
    worktreeStatus?: unknown
    diff?: () => Promise<Response>
    merge?: () => Promise<Response>
    subscribe?: (handler: (event: never) => void) => () => void
  } = {}
) {
  const snapshot = snapshotWith(sessionStatus, opts.partial, opts.thought, opts.failure)
  if (opts.pending) snapshot.pending_input = opts.pending
  if (opts.commands) snapshot.commands = opts.commands
  if (opts.worktree)
    snapshot.task = {
      ...(snapshot.task as NonNullable<SessionSnapshot['task']>),
      worktree: opts.worktree,
    }
  fetchMock.mockImplementation((input: unknown) => {
    const url = String(input)
    if (url === '/api/sessions/s-1') return Promise.resolve(json(snapshot))
    if (url.startsWith('/api/sessions/s-1/messages'))
      return opts.messagesFetch ? opts.messagesFetch() : Promise.resolve(json(opts.messages ?? []))
    if (url.startsWith('/api/sessions/s-1/events')) return Promise.resolve(json([]))
    if (url === '/api/nodes') return Promise.resolve(json([]))
    if (url.startsWith('/api/tasks/t-1/subtasks'))
      return Promise.resolve(json({ subtasks: opts.subtasks ?? [] }))
    if (url === '/api/tasks/t-1/worktree')
      return Promise.resolve(
        json(
          opts.worktreeStatus ?? {
            path: '/tmp/wt',
            branch: 'fleetdeck/abcd1234',
            base: 'main',
            commits: 1,
            dirty_files: 2,
            insertions: 3,
            deletions: 1,
          }
        )
      )
    if (url === '/api/tasks/t-1/worktree/diff')
      return (opts.diff ?? (() => Promise.resolve(json({ base: 'main', patch: '' }))))()
    if (url === '/api/tasks/t-1/worktree/merge')
      return (opts.merge ?? (() => Promise.resolve(json(snapshot.task))))()
    if (url === '/api/sessions/s-1/send') return (opts.send ?? (() => Promise.resolve(json({}))))()
    if (url === '/api/sessions/s-1/cancel')
      return (opts.cancel ?? (() => Promise.resolve(json({}))))()
    throw new Error(`unexpected fetch: ${url}`)
  })
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const tree = (connected: boolean) => (
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <WebSocketContext.Provider
          value={{
            connected,
            connectionState: connected ? 'open' : 'closed',
            error: null,
            subscribe: opts.subscribe ?? (() => () => {}),
          }}
        >
          <SessionView sessionId="s-1" />
        </WebSocketContext.Provider>
      </MemoryRouter>
    </QueryClientProvider>
  )
  const result = render(tree(opts.connected ?? false))
  // `tree` lets a test rerender the same providers with a different socket
  // state (e.g. a reconnect that refetches the transcript).
  return { ...result, tree }
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

describe.each(['done', 'failed'] as const)('SessionView finished session (%s)', (status) => {
  it('enables the composer with continue copy and sends via the send API', async () => {
    renderView(status)
    const box = await screen.findByPlaceholderText(
      'Continue the conversation… (Enter to send, Shift+Enter for a new line)'
    )
    expect((box as HTMLTextAreaElement).disabled).toBe(false)
    fireEvent.change(box, { target: { value: 'one more thing' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(sendCall?.[1]).toMatchObject({
      method: 'POST',
      body: JSON.stringify({ message: 'one more thing' }),
    })
  })
})

describe('SessionView slash commands', () => {
  it('offers advertised commands and sends the picked one as a prompt', async () => {
    renderView('done', {
      connected: true,
      commands: [
        { name: 'compact', description: 'Compact the conversation' },
        { name: 'model', description: 'Switch model', input_hint: 'provider/model' },
      ],
    })
    const box = await screen.findByPlaceholderText(
      'Continue the conversation… (Enter to send, Shift+Enter for a new line)'
    )
    fireEvent.change(box, { target: { value: '/co' } })

    const menu = await screen.findByRole('listbox', { name: 'Slash commands' })
    expect(within(menu).getByText('/compact')).toBeTruthy()
    expect(within(menu).queryByText('/model')).toBeNull()

    // Enter picks the highlighted command instead of sending the prefix.
    fireEvent.keyDown(box, { key: 'Enter' })
    expect((box as HTMLTextAreaElement).value).toBe('/compact ')

    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(sendCall?.[1]).toMatchObject({
      method: 'POST',
      body: JSON.stringify({ message: '/compact' }),
    })
  })

  it('shows every advertised command instead of a fixed first page', async () => {
    const commands = Array.from({ length: 10 }, (_, index) => ({
      name: `cmd-${index}`,
      description: `Command ${index}`,
    }))
    renderView('done', { connected: true, commands })
    const box = await screen.findByPlaceholderText(
      'Continue the conversation… (Enter to send, Shift+Enter for a new line)'
    )
    fireEvent.change(box, { target: { value: '/' } })
    const menu = await screen.findByRole('listbox', { name: 'Slash commands' })
    expect(within(menu).getByText('/cmd-0')).toBeTruthy()
    expect(within(menu).getByText('/cmd-9')).toBeTruthy()
  })

  it('leaves ordinary text unslashed and sendable', async () => {
    renderView('done', {
      connected: true,
      commands: [{ name: 'compact', description: 'Compact the conversation' }],
    })
    const box = await screen.findByPlaceholderText(
      'Continue the conversation… (Enter to send, Shift+Enter for a new line)'
    )
    fireEvent.change(box, { target: { value: 'plain instruction' } })
    expect(screen.queryByRole('listbox', { name: 'Slash commands' })).toBeNull()
    fireEvent.keyDown(box, { key: 'Enter' })
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(sendCall?.[1]).toMatchObject({
      body: JSON.stringify({ message: 'plain instruction' }),
    })
  })
})

describe('SessionView failure reason', () => {
  it('shows the persisted reason after a reload', async () => {
    renderView('failed', { failure: 'acp: agent exited: exit status 2' })
    expect(await screen.findByText('This task failed')).toBeTruthy()
    expect(screen.getByText('acp: agent exited: exit status 2')).toBeTruthy()
  })

  it('shows the reason from a live failed state event', async () => {
    const subscribers: Array<(event: unknown) => void> = []
    renderView('running', {
      connected: true,
      subscribe: (handler) => {
        subscribers.push(handler as (event: unknown) => void)
        return () => {}
      },
    })
    await waitFor(() => expect(subscribers.length).toBeGreaterThan(0))
    // Let the snapshot land first: the gap-fill sync (running) must not clobber
    // the live failure this test then emits.
    await screen.findByPlaceholderText('Steer the agent… (sending interrupts the current turn)')

    subscribers.forEach((h) =>
      h({
        type: 'session.state_changed',
        data: {
          session_id: 's-1',
          status: 'failed',
          error: 'acp: prompt stopped: refusal',
        },
      })
    )

    expect(await screen.findByText('This task failed')).toBeTruthy()
    expect(screen.getByText('acp: prompt stopped: refusal')).toBeTruthy()
  })
})

const PERMISSION_PROMPT =
  'nix flake update 2>&1 | tail -40\n\n[permission_request] options=' +
  '[{"id":"allow_once","label":"Allow once"},{"id":"reject_once","label":"Reject"}]'

describe('SessionView permission ask', () => {
  it('replies with the picked option and keeps the card until the hub answers', async () => {
    renderView('awaiting_user', { pending: PERMISSION_PROMPT, connected: true })

    fireEvent.click(await screen.findByRole('button', { name: 'Allow once' }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(sendCall?.[1]).toMatchObject({
      method: 'POST',
      body: JSON.stringify({ message: '[permission_response] option_id="allow_once"' }),
    })
  })

  it('keeps the picker and reports a rejected reply instead of failing silently', async () => {
    renderView('awaiting_user', {
      pending: PERMISSION_PROMPT,
      connected: true,
      send: () => Promise.resolve(json({ error: 'session is running' }, 409)),
    })

    fireEvent.click(await screen.findByRole('button', { name: 'Allow once' }))
    await waitFor(() => expect(document.body.textContent).toContain('HTTP 409: session is running'))
    // The card (and its buttons) must survive the failed reply.
    expect(await screen.findByRole('button', { name: /Allow once/ })).toBeTruthy()
  })

  it('still sends when the history endpoint has no messages yet (null cache)', async () => {
    // A live session's buffer starts empty; an older hub answered null, which
    // crashed the optimistic cache update before the reply left the browser.
    renderView('awaiting_user', {
      pending: PERMISSION_PROMPT,
      connected: true,
      messages: null,
    })

    fireEvent.click(await screen.findByRole('button', { name: /Allow once/ }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
  })
})

describe('SessionView worktree panel', () => {
  it('shows the checkout summary and merges it on confirm', async () => {
    const mergedTask = {
      ...doneTask,
      status: 'done',
      worktree: {
        path: '/tmp/wt',
        branch: 'fleetdeck/abcd1234',
        base: 'main',
        merged_at: '2026-12-02T00:00:00Z',
      },
    }
    renderView('done', {
      connected: true,
      worktree: { path: '/tmp/wt', branch: 'fleetdeck/abcd1234', base: 'main' },
      merge: () => Promise.resolve(json(mergedTask)),
    })

    expect(await screen.findByText('fleetdeck/abcd1234')).toBeTruthy()
    expect(await screen.findByText('1 commits ahead · 2 changed files, +3 −1')).toBeTruthy()

    fireEvent.click(screen.getAllByRole('button', { name: 'Merge into main' })[0])
    const confirm = await waitFor(() => {
      const pop = document.querySelector('.ant-popconfirm')
      if (!pop) throw new Error('confirm popover did not open')
      return pop as HTMLElement
    })
    fireEvent.click(within(confirm).getByRole('button', { name: 'Merge into main' }))

    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/tasks/t-1/worktree/merge')).toBe(
        true
      )
    )
    expect(await screen.findByText('Merged into main')).toBeTruthy()
  })

  it('loads the worktree diff on demand and renders it in a drawer', async () => {
    renderView('done', {
      connected: true,
      worktree: { path: '/tmp/wt', branch: 'fleetdeck/abcd1234', base: 'main' },
      diff: () =>
        Promise.resolve(
          json({
            base: 'deadbee',
            patch: 'diff --git a/a.txt b/a.txt\n@@ -1 +1 @@\n-old\n+new\n',
            truncated: false,
          })
        ),
    })

    fireEvent.click(await screen.findByRole('button', { name: 'View diff' }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/tasks/t-1/worktree/diff')).toBe(
        true
      )
    )
    expect(await screen.findByRole('table', { name: 'Diff viewer' })).toBeTruthy()
    expect(await screen.findByText('+new')).toBeTruthy()
  })

  it('keeps the node error visible when merging fails', async () => {
    renderView('done', {
      connected: true,
      worktree: { path: '/tmp/wt', branch: 'fleetdeck/abcd1234', base: 'main' },
      merge: () =>
        Promise.resolve(json({ error: 'treefmt: files were modified by this hook' }, 409)),
    })

    fireEvent.click((await screen.findAllByRole('button', { name: 'Merge into main' }))[0])
    const confirm = await waitFor(() => {
      const pop = document.querySelector('.ant-popconfirm')
      if (!pop) throw new Error('confirm popover did not open')
      return pop as HTMLElement
    })
    fireEvent.click(within(confirm).getByRole('button', { name: 'Merge into main' }))

    expect(await screen.findByText('Worktree action failed')).toBeTruthy()
    const alert = (await screen.findByText('Worktree action failed')).closest('.ant-alert')
    if (!alert) throw new Error('inline worktree error alert did not render')
    expect(
      within(alert as HTMLElement).getByText(/treefmt: files were modified by this hook/)
    ).toBeTruthy()
  })
})

describe('SessionView reasoning trace', () => {
  it('renders the live thought stream and drops it once the answer lands', async () => {
    // Several hooks subscribe to the socket; broadcast to all of them.
    const subscribers: Array<(event: unknown) => void> = []
    renderView('running', {
      connected: true,
      subscribe: (handler) => {
        subscribers.push(handler as (event: unknown) => void)
        return () => {
          const i = subscribers.indexOf(handler as (event: unknown) => void)
          if (i >= 0) subscribers.splice(i, 1)
        }
      },
    })
    await waitFor(() => expect(subscribers.length).toBeGreaterThan(0))
    const emit = (event: unknown) => subscribers.forEach((h) => h(event))

    emit({ type: 'session.thought', data: { session_id: 's-1', text: 'weighing the options' } })
    expect(await screen.findByText('weighing the options')).toBeTruthy()

    emit({
      type: 'session.state_changed',
      data: { session_id: 's-1', status: 'awaiting_user' },
    })
    // A permission pause keeps the trace.
    expect(screen.queryByText('weighing the options')).toBeTruthy()

    emit({
      type: 'session.message',
      data: {
        session_id: 's-1',
        message: { id: 'm-9', session_id: 's-1', role: 'assistant', content: 'done' },
      },
    })
    await waitFor(() => expect(screen.queryByText('weighing the options')).toBeNull())
  })
})

describe('SessionView running session', () => {
  it('enables the composer to steer the live turn', async () => {
    renderView('running')
    const box = await screen.findByPlaceholderText(
      'Steer the agent… (sending interrupts the current turn)'
    )
    expect((box as HTMLTextAreaElement).disabled).toBe(false)
    expect(
      screen.getByText(
        "Sending interrupts the agent's current turn and passes this as the new instruction."
      )
    ).toBeTruthy()

    fireEvent.change(box, { target: { value: 'Actually, use the other API' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(JSON.parse(String(sendCall?.[1]?.body))).toEqual({
      message: 'Actually, use the other API',
    })
  })

  it('queues the message instead of steering when the toggle is on', async () => {
    renderView('running')
    const toggle = await screen.findByRole('checkbox', { name: 'Queue after current turn' })
    fireEvent.click(toggle)

    const box = await screen.findByPlaceholderText('Queue a message… (runs after the current turn)')
    expect(
      screen.getByText(
        'The message waits until the current turn finishes, then runs as the next prompt without interrupting the agent.'
      )
    ).toBeTruthy()
    fireEvent.change(box, { target: { value: 'After this, run the tests' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))

    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/send')).toBe(true)
    )
    const sendCall = fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/send')
    expect(JSON.parse(String(sendCall?.[1]?.body))).toEqual({
      message: 'After this, run the tests',
      queue: true,
    })
    expect(await screen.findByText('Message queued for after the current turn')).toBeTruthy()
  })

  it('stops the live turn after confirmation', async () => {
    renderView('running')
    fireEvent.click(await screen.findByRole('button', { name: 'Stop' }))

    const confirm = await waitFor(() => {
      const pop = document.querySelector('.ant-popconfirm')
      if (!pop) throw new Error('confirm popover did not open')
      return pop as HTMLElement
    })
    fireEvent.click(within(confirm).getByRole('button', { name: 'Stop' }))

    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([url]) => url === '/api/sessions/s-1/cancel')).toBe(true)
    )
    expect(
      fetchMock.mock.calls.find(([url]) => url === '/api/sessions/s-1/cancel')?.[1]
    ).toMatchObject({ method: 'POST' })
  })

  it('surfaces a stop failure instead of pretending the task ended', async () => {
    renderView('running', {
      cancel: () => Promise.resolve(json({ error: 'node offline' }, 503)),
    })
    fireEvent.click(await screen.findByRole('button', { name: 'Stop' }))
    const confirm = await waitFor(() => {
      const pop = document.querySelector('.ant-popconfirm')
      if (!pop) throw new Error('confirm popover did not open')
      return pop as HTMLElement
    })
    fireEvent.click(within(confirm).getByRole('button', { name: 'Stop' }))

    expect(await screen.findByText(/Task not stopped/)).toBeTruthy()
  })

  it('restores the in-progress stream from the snapshot after a reload', async () => {
    renderView('running', { connected: true, partial: 'Half an answer, still streaming' })
    // The live delta is not in the durable event stream; only the snapshot's
    // partial_output can bring it back on a mid-turn refresh.
    expect(await screen.findByText('Half an answer, still streaming')).toBeTruthy()
  })

  it('restores the reasoning trace from the snapshot after a reload', async () => {
    renderView('running', { connected: true, thought: 'weighing the options' })
    expect(await screen.findByText('weighing the options')).toBeTruthy()
  })
})

describe('SessionView subtasks', () => {
  it('applies a subtask.updated frame without waiting for a refetch', async () => {
    const subscribers: Array<(event: unknown) => void> = []
    renderView('running', {
      connected: true,
      subtasks: [
        { id: 'st-1', task_id: 't-1', title: 'Research', status: 'pending', sort_order: 0 },
      ],
      subscribe: (handler) => {
        subscribers.push(handler as (event: unknown) => void)
        return () => {
          const i = subscribers.indexOf(handler as (event: unknown) => void)
          if (i >= 0) subscribers.splice(i, 1)
        }
      },
    })
    expect(await screen.findByText('Pending')).toBeTruthy()
    const before = fetchMock.mock.calls.filter(([url]) =>
      String(url).startsWith('/api/tasks/t-1/subtasks')
    ).length

    subscribers.forEach((h) =>
      h({
        type: 'subtask.updated',
        data: {
          task_id: 't-1',
          subtask: { id: 'st-1', task_id: 't-1', title: 'Research', status: 'done', sort_order: 0 },
        },
      })
    )

    expect(await screen.findByText('Done')).toBeTruthy()
    expect(
      fetchMock.mock.calls.filter(([url]) => String(url).startsWith('/api/tasks/t-1/subtasks'))
        .length
    ).toBe(before)
  })
})

describe('SessionView transcript loading', () => {
  it('shows a reading indicator instead of an empty transcript while a refetch is in flight', async () => {
    let resolveRead: ((response: Response) => void) | undefined
    let reads = 0
    const view = renderView('done', {
      messagesFetch: () => {
        reads += 1
        if (reads === 1) return Promise.resolve(json([]))
        // ES2023 (tsconfig lib) lacks Promise.withResolvers; hold the resolver
        // to finish this read after the assertion.
        return new Promise<Response>((resolve) => {
          resolveRead = resolve
        })
      },
    })

    // A settled empty read is the agent genuinely saying nothing yet.
    expect(await screen.findByText("The agent hasn't said anything yet.")).toBeTruthy()

    // A reconnect re-reads the node transcript; until it lands the pane must
    // not claim the session is silent.
    view.rerender(view.tree(true))
    expect(await screen.findByText('Loading messages…')).toBeTruthy()
    expect(screen.queryByText("The agent hasn't said anything yet.")).toBeNull()

    resolveRead?.(json([]))
    await waitFor(() => expect(screen.queryByText('Loading messages…')).toBeNull())
    expect(screen.getByText("The agent hasn't said anything yet.")).toBeTruthy()
  })
})

describe('SessionView transcript window', () => {
  // A long task accumulates far more rows than a page should render; the view
  // keeps only the tail mounted and reveals history in pages.
  const history = Array.from({ length: 150 }, (_, i) => ({
    id: `m-${i}`,
    session_id: 's-1',
    role: 'assistant',
    content: `Message ${i}`,
    created_at: '2026-09-28T00:00:00Z',
  }))

  it('renders the newest page and reveals earlier rows on demand', async () => {
    renderView('done', { messages: history })
    expect(await screen.findByText('Message 149')).toBeTruthy()
    // Rows beyond the page are not in the DOM at all.
    expect(screen.queryByText('Message 49')).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: 'Show earlier messages' }))

    expect(await screen.findByText('Message 0')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Show earlier messages' })).toBeNull()
  })
})
