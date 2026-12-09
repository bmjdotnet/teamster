import { expect, test, mock } from 'claude-code/testing'

type World = {
  sid: string
  env: Record<string, string> | undefined
  agents: any[]
  usage: any
  fetches: { url: string; body: any }[]
  settingsReads: number
  hostnameRuns: number
  listCalls: number
  failFetch: boolean
  hang: boolean
  hostFail: boolean
  hung: (() => void)[]
  failList: boolean
  gate?: Promise<void>
  reply: { status: number; body: unknown }
}

const ENV = { TEAMSTER_DATA_DIR: '/d', TEAMSTER_HOOK_SERVER_URL: 'http://h:1/event', TEAMSTER_HOST: 'hubby' }

const SUB = {
  id: 'a6eebd5a41692ed44', name: 'probe1', type: 'general-purpose', kind: 'local_agent', status: 'running',
  taskStatus: 'running', description: 'd', label: 'd', startTime: 0, cwd: '/', model: 'claude-haiku-5-5',
  contextWindowSize: 1000000, tokenCount: 14451, tokenSamples: [14451], hasRow: true,
}
const MATE = {
  id: 'amate1-5138', teammateId: 'mate1@session-f6622760', name: 'mate1', type: 'teammate', kind: 'in_process_teammate',
  status: 'idle', taskStatus: 'running', description: '', label: '', startTime: 0, cwd: '/', model: 'claude-haiku-5-5',
  contextWindowSize: 200000, tokenCount: 50000, tokenSamples: [], hasRow: true,
}
const PANE = { id: 'pane@t', teammateId: 'pane@t', name: 'pane', type: 'teammate', kind: 'in_process_teammate', status: 'running',
  taskStatus: 'running', description: '', label: '', startTime: 0, cwd: '/', tokenCount: 0, tokenSamples: [], hasRow: true }

const BREAKDOWN = {
  categories: [
    { name: 'System prompt', tokens: 5279, color: 'promptBorder', isDeferred: false, kind: 'used' },
    { name: 'System tools', tokens: 24196, color: 'inactive', isDeferred: false, kind: 'used' },
    { name: 'MCP tools (deferred)', tokens: 9762, color: 'inactive', isDeferred: true, kind: 'deferred' },
    { name: 'Memory files', tokens: 2908, color: 'claude', isDeferred: false, kind: 'used' },
    { name: 'Messages', tokens: 9573, color: 'purple', isDeferred: false, kind: 'used' },
    { name: 'Autocompact buffer', tokens: 33000, color: 'inactive', isDeferred: false, kind: 'buffer' },
    { name: 'Free space', tokens: 922167, color: 'promptBorder', isDeferred: false, kind: 'free' },
  ],
  totalTokens: 44833, maxTokens: 1000000, rawMaxTokens: 1000000, autocompactSource: 'model-default', percentage: 4,
  gridRows: [[{ color: 'x', isFilled: true, categoryName: 'Messages', tokens: 1 }]], model: 'claude-haiku-5-5',
  memoryFiles: [{ path: '/m/CLAUDE.md', type: 'Project', tokens: 2908 }], mcpTools: [{ name: 'mcp__x__y', serverName: 'x', tokens: 9762, isLoaded: false }],
  agents: [], autoCompactThreshold: 967000, isAutoCompactEnabled: true, apiUsage: null,
}

function setup(on: any, over: Partial<World> = {}) {
  const w: World = {
    sid: 'sid-1', env: ENV, agents: [SUB], fetches: [], settingsReads: 0, hostnameRuns: 0, listCalls: 0, failFetch: false, hang: false, hostFail: false, hung: [], failList: false, reply: { status: 200, body: {} },
    usage: { startedAt: 0, rateLimits: [], context: { tokens: 44830, window: 1000000, percent: 4, breakdown: BREAKDOWN } },
    ...over,
  }
  const clock = mock.clock(on)
  on('command.register', () => ({ value: { command: 'x' } }))
  on('session.start', (_: any, e: any) => ({ cwd: e.cwd }))
  on('turn.complete', (_: any, e: any) => ({ text: e.answer }))
  on('session.measure', (_: any, e: any) => ({ changed: e.changed }))
  on('session.id', () => ({ value: w.sid }))
  on('settings.read', () => { w.settingsReads++; return { value: w.env ? { env: w.env } : {} } })
  on('fs.read', (_: any, e: any) => { throw new Error(`$.fs.read(${e.path}) failed: ENOENT`) })
  on('agent.list', () => { w.listCalls++; if (w.failList) throw new Error('list failed'); return { value: w.agents } })
  on('session.usage', () => ({ value: w.usage }))
  on('process.run', (_: any, e: any) => {
    w.hostnameRuns++
    if (w.hostFail) return { value: { exitCode: 1, stdout: '', stderr: 'hostname: not found', isStdoutTruncated: false, isStderrTruncated: false } }
    return { value: { exitCode: 0, stdout: 'hubhost.example.lan\n', stderr: '', isStdoutTruncated: false, isStderrTruncated: false } }
  })
  on('http.fetch', async (_: any, e: any) => {
    const r = { url: e.url, body: e.init?.body ? JSON.parse(e.init.body) : undefined }
    w.fetches.push(r)
    if (w.gate) await w.gate
    if (w.hang) await new Promise<void>(r => w.hung.push(r))
    if (w.failFetch) throw new Error('connect refused')
    return { value: { status: w.reply.status, ok: w.reply.status < 300, headers: {}, text: JSON.stringify(w.reply.body) } }
  })
  return { w, clock }
}

const ctx = (w: World) => w.fetches.filter(f => f.url.endsWith('/context'))
const agentPosts = (w: World) => ctx(w).filter(f => f.body.agent_id)
const leadPosts = (w: World) => ctx(w).filter(f => f.body.agent_name === '' && !f.body.agent_id)

async function start($: any, interactive = true) {
  await $.session.start({ cwd: '/', surface: interactive ? 'terminal' : null, isInteractive: interactive })
}

// Interactive posts are fire-and-forget, so a test waits (real time) for the effect.
async function until(cond: () => boolean) {
  for (let i = 0; i < 200 && !cond(); i++) await new Promise(r => setTimeout(r, 5))
}
const settle = () => new Promise(r => setTimeout(r, 50))

async function measure($: any, changed: string[] = ['context']) {
  const { context, rateLimits } = { context: { tokens: 44830, window: 1000000, percent: 4 }, rateLimits: [] }
  await $.session.measure({ context, rateLimits, changed })
}

test('headless: the reporter is inert like the waker: no timer, no listing, no post on any event', async ($, on) => {
  const { w, clock } = setup(on)
  on('agent.report', (_: any, e: any) => ({ text: e.text }))
  await start($, false)
  await clock.advance(60000)
  await $.turn.complete({ turnId: 't1', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  const r: any = await $.agent.report({ agentId: SUB.id, subagentType: 'general-purpose', provider: 'builtin', status: 'completed', text: 'ok' })
  await measure($)
  await settle()
  expect(r.text).toBe('ok')
  expect(w.fetches.length).toBe(0)
  expect(w.listCalls).toBe(0)
  expect(w.settingsReads).toBe(0)
  expect(w.hostnameRuns).toBe(0)
})

test('agent totals are reported with the contract shape, and the waker does not dial without a credential', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(5000)
  expect(w.fetches.some(f => f.url.includes('/subscribe'))).toBe(false)
  const p = agentPosts(w)
  expect(p.length).toBe(1)
  expect(p[0].url).toBe('http://h:1/context')
  expect(p[0].body).toEqual({
    session_id: 'sid-1', host: 'hubby', agent_id: 'a6eebd5a41692ed44', agent_name: '@probe1', source: 'mod',
    context_window_size: 1000000, used_percentage: 1.45, total_input_tokens: 14451, model: 'claude-haiku-5-5',
    statusline_json: JSON.stringify({ status: 'running', taskStatus: 'running', kind: 'local_agent', type: 'general-purpose' }),
  })
})

test('a teammate is named from its name, and one per agent is posted', async ($, on) => {
  const { w, clock } = setup(on, { agents: [SUB, MATE] })
  await start($)
  await clock.advance(5000)
  const byId = Object.fromEntries(agentPosts(w).map(f => [f.body.agent_id, f.body]))
  expect(byId['amate1-5138'].agent_name).toBe('@mate1')
  expect(byId['amate1-5138'].used_percentage).toBe(25)
  expect(Object.keys(byId).length).toBe(2)
})

test('an agent without a window (a pane teammate) is skipped and nothing is read for it', async ($, on) => {
  const { w, clock } = setup(on, { agents: [PANE] })
  await start($)
  await clock.advance(60000)
  expect(ctx(w).length).toBe(0)
  expect(w.hostnameRuns).toBe(0)
})

test('unchanged readings are deduped, with a heartbeat inside hookd\'s 60 s freshness window', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(5000)
  await clock.advance(20000)
  expect(agentPosts(w).length).toBe(1)
  await clock.advance(20000)
  expect(agentPosts(w).length).toBe(2)
})

test('a report hookd skipped (agent not in the roster yet) or failed is retried on the next tick', async ($, on) => {
  const { w, clock } = setup(on)
  w.reply = { status: 200, body: { status: 'skipped', reason: 'agent not resolved' } }
  await start($)
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(1)
  w.reply = { status: 503, body: {} }
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(2)
  w.reply = { status: 200, body: { status: 'ok' } }
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(3)
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(3)
})

test('a changed reading is posted on the next tick', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(5000)
  w.agents = [{ ...SUB, tokenCount: 16067, status: 'idle', taskStatus: 'completed' }]
  await clock.advance(5000)
  const p = agentPosts(w)
  expect(p.length).toBe(2)
  expect(p[1].body.total_input_tokens).toBe(16067)
})

test("a subagent's turn end reports at once, without waiting for the tick", async ($, on) => {
  const { w } = setup(on)
  await start($)
  await $.turn.complete({ turnId: 't1', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  await until(() => agentPosts(w).length > 0)
  expect(agentPosts(w).length).toBe(1)
})

test("a subagent's report reports the listing taken before delivery, and the report passes through unchanged", async ($, on) => {
  const { w } = setup(on)
  on('agent.report', (_: any, e: any) => { w.agents = []; return { text: e.text } })
  await start($)
  w.agents = [{ ...SUB, tokenCount: 17139, status: 'idle', taskStatus: 'completed' }]
  const r: any = await $.agent.report({ agentId: SUB.id, subagentType: 'general-purpose', provider: 'builtin', status: 'completed', text: 'ok' })
  expect(r.text).toBe('ok')
  await until(() => agentPosts(w).length > 0)
  expect(agentPosts(w).map(p => p.body.total_input_tokens)).toEqual([17139])
})

test('a reading asked for while a pass is running is not dropped', async ($, on) => {
  const { w } = setup(on)
  let release = () => {}
  w.gate = new Promise<void>(r => { release = r })
  await start($)
  const first = $.turn.complete({ turnId: 't1', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  for (let i = 0; i < 200 && w.fetches.length === 0; i++) await new Promise(r => setTimeout(r, 5))
  expect(w.fetches.length).toBe(1)
  w.agents = [{ ...SUB, tokenCount: 99999 }]
  const second = $.turn.complete({ turnId: 't2', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  w.gate = undefined
  release()
  await first
  await second
  await until(() => agentPosts(w).length >= 2)
  expect(agentPosts(w).map(p => p.body.total_input_tokens)).toEqual([14451, 99999])
})

test("the main loop's turn end does not trigger an agent report", async ($, on) => {
  const { w } = setup(on)
  await start($)
  await $.turn.complete({ turnId: 't1', answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  await settle()
  expect(agentPosts(w).length).toBe(0)
})

test('session.measure posts the lead row with the engine breakdown in snake_case', async ($, on) => {
  const { w, clock } = setup(on, { agents: [] })
  await start($)
  await clock.advance(1000)
  await measure($)
  await until(() => leadPosts(w).length > 0)
  const p = leadPosts(w)
  expect(p.length).toBe(1)
  const b = p[0].body
  expect(b).toMatchObject({ session_id: 'sid-1', host: 'hubby', agent_name: '', source: 'mod',
    context_window_size: 1000000, used_percentage: 4, total_input_tokens: 44830 })
  expect(b.context_breakdown.source).toBe('engine')
  expect(b.context_breakdown.window).toBe(1000000)
  expect(b.context_breakdown.total_tokens).toBe(44833)
  expect(b.context_breakdown.autocompact_threshold).toBe(967000)
  expect(b.context_breakdown.measured_at).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z$/)
  expect(b.context_breakdown.categories.map((c: any) => c.name)).toEqual(
    ['system_prompt', 'system_tools', 'mcp_tools_deferred', 'memory_files', 'messages', 'autocompact_buffer', 'free'])
  expect(b.context_breakdown.categories[2]).toEqual({ name: 'mcp_tools_deferred', tokens: 9762, kind: 'deferred' })
  expect(JSON.stringify(b.context_breakdown)).not.toContain('gridRows')
  expect(JSON.stringify(b.context_breakdown)).not.toContain('mcp__x__y')
  expect(JSON.stringify(b.context_breakdown).length).toBeLessThan(8192)
})

test('session.measure without a context change, or before the first response, posts nothing', async ($, on) => {
  const { w } = setup(on, { agents: [] })
  await start($)
  await measure($, ['cost'])
  await settle()
  expect(leadPosts(w).length).toBe(0)
  w.usage = { startedAt: 0, rateLimits: [], context: { window: 1000000, breakdown: BREAKDOWN } }
  await measure($)
  await settle()
  expect(leadPosts(w).length).toBe(0)
})

test('no TEAMSTER_HOST: the short hostname is asked once and reused', async ($, on) => {
  const { w, clock } = setup(on, { env: { TEAMSTER_HOOK_SERVER_URL: 'http://h:1/event' } })
  await start($)
  await clock.advance(5000)
  w.agents = [{ ...SUB, tokenCount: 20000 }]
  await clock.advance(5000)
  await measure($)
  await until(() => ctx(w).length >= 3)
  expect(ctx(w).map(f => f.body.host)).toEqual(['hubhost', 'hubhost', 'hubhost'])
  expect(w.hostnameRuns).toBe(1)
})

test('no hub url: nothing is posted', async ($, on) => {
  const { w, clock } = setup(on, { env: { TEAMSTER_DATA_DIR: '/d' } })
  await start($)
  await clock.advance(10000)
  await measure($)
  await settle()
  expect(ctx(w).length).toBe(0)
})

test('failures are swallowed: a dead hub or a failing list never throws, and reporting resumes', async ($, on) => {
  const { w, clock } = setup(on, { failFetch: true, failList: true })
  await start($)
  await clock.advance(5000)
  await measure($)
  await $.turn.complete({ turnId: 't1', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' })
  w.failList = false
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(1)
  w.failFetch = false
  w.agents = [{ ...SUB, tokenCount: 1 }]
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(2)
})

test('a hub that never answers cannot wedge reporting: the POST times out, reporting parks, then resumes', async ($, on) => {
  const { w, clock } = setup(on, { hang: true })
  await start($)
  await clock.advance(5000)
  expect(agentPosts(w).length).toBe(1)
  await clock.advance(2000)
  w.agents = [{ ...SUB, tokenCount: 20000 }]
  await clock.advance(25000)
  expect(agentPosts(w).length).toBe(1)
  w.hang = false
  await clock.advance(10000)
  expect(agentPosts(w).length).toBe(1)
  for (const r of w.hung.splice(0)) r()
  await clock.advance(5000)
  const p = agentPosts(w)
  expect(p.length).toBe(2)
  expect(p[1].body.total_input_tokens).toBe(20000)
})

test('interactive events never wait on a black-holed hub', async ($, on) => {
  const { w } = setup(on, { hang: true })
  on('agent.report', (_: any, e: any) => ({ text: e.text }))
  await start($)
  const race = (p: Promise<unknown>) => Promise.race([p.then(() => 'returned'), new Promise(r => setTimeout(() => r('waiting'), 300))])
  expect(await race($.turn.complete({ turnId: 't1', agentId: SUB.id, answer: 'ok', durationMs: 1, isAborted: false, reason: 'answer' }))).toBe('returned')
  await until(() => w.fetches.length > 0)
  expect(await race($.agent.report({ agentId: SUB.id, subagentType: 'general-purpose', provider: 'builtin', status: 'completed', text: 'ok' }))).toBe('returned')
  expect(await race(measure($))).toBe('returned')
})

test('interactive: a report delivered while a pass is busy still posts the listing taken before delivery', async ($, on) => {
  const { w, clock } = setup(on)
  let release = () => {}
  w.gate = new Promise<void>(r => { release = r })
  on('agent.report', (_: any, e: any) => { w.agents = []; return { text: e.text } })
  await start($)
  await clock.advance(5000)
  for (let i = 0; i < 200 && w.fetches.length === 0; i++) await new Promise(r => setTimeout(r, 5))
  expect(agentPosts(w).length).toBe(1)
  w.agents = [{ ...SUB, tokenCount: 17139, status: 'idle', taskStatus: 'completed' }]
  const r: any = await $.agent.report({ agentId: SUB.id, subagentType: 'general-purpose', provider: 'builtin', status: 'completed', text: 'ok' })
  expect(r.text).toBe('ok')
  w.gate = undefined
  release()
  for (let i = 0; i < 200 && agentPosts(w).length < 2; i++) await new Promise(r => setTimeout(r, 5))
  expect(agentPosts(w).map(p => p.body.total_input_tokens)).toEqual([14451, 17139])
})

test('a failed hostname lookup is remembered and nothing is posted under an invented host', async ($, on) => {
  const { w, clock } = setup(on, { env: { TEAMSTER_HOOK_SERVER_URL: 'http://h:1/event' }, hostFail: true })
  await start($)
  await clock.advance(5000)
  w.agents = [{ ...SUB, tokenCount: 20000 }]
  await clock.advance(5000)
  await measure($)
  await settle()
  expect(ctx(w).length).toBe(0)
  expect(w.hostnameRuns).toBe(1)
})

test('hookd storing the totals but dropping the breakdown counts as posted, not as a retry', async ($, on) => {
  const { w, clock } = setup(on)
  w.reply = { status: 200, body: { status: 'ok', breakdown: 'dropped_too_large' } }
  await start($)
  await clock.advance(5000)
  await clock.advance(10000)
  expect(agentPosts(w).length).toBe(1)
  await measure($)
  await until(() => leadPosts(w).length >= 1)
  await measure($)
  await until(() => leadPosts(w).length >= 2)
  expect(leadPosts(w).length).toBe(2)
})
