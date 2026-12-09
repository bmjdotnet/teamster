import { expect, test, mock } from 'claude-code/testing'

type Req = { url: string; auth: string; body: any }
type World = {
  sid: string
  env: Record<string, string> | undefined
  files: Record<string, string>
  agents: string[]
  hub: (r: Req) => { status: number; body: unknown } | 'throw'
  sent: any[]
  submitted: any[]
  fetches: Req[]
  reads: string[]
  settingsReads: number
  logs: string[]
}

const ENV = { TEAMSTER_DATA_DIR: '/d', TEAMSTER_HOOK_SERVER_URL: 'http://h:1/event' }
const POLL_OK = { enabled: true, hold_ms: 20000, next_in_ms: 0, wakes: [] }

function setup(on: any, over: Partial<World> = {}) {
  const w: World = {
    sid: 'sid-1', env: ENV, files: { '/d/subscribe/sid-1.tok': 'tok-AAAA-0123456789' }, agents: ['amate-1'],
    hub: () => ({ status: 200, body: POLL_OK }), sent: [], submitted: [], fetches: [], reads: [], settingsReads: 0, logs: [],
    ...over,
  }
  const clock = mock.clock(on)
  on('command.register', () => ({ value: { command: 'x' } }))
  on('session.start', (_: any, e: any) => ({ cwd: e.cwd }))
  on('session.end', (_: any, e: any) => ({ sessionId: e.sessionId }))
  on('session.id', () => ({ value: w.sid }))
  on('settings.read', () => { w.settingsReads++; return { value: w.env ? { env: w.env } : {} } })
  on('fs.read', (_: any, e: any) => {
    w.reads.push(e.path)
    if (!(e.path in w.files)) throw new Error(`$.fs.read(${e.path}) failed: ENOENT`)
    return { value: w.files[e.path] }
  })
  on('http.fetch', (_: any, e: any) => {
    const auth = String(e.init?.headers?.authorization ?? '')
    const r: Req = { url: e.url, auth, body: e.init?.body ? JSON.parse(e.init.body) : undefined }
    w.fetches.push(r)
    const out = w.hub(r)
    if (out === 'throw') throw new Error('connect refused')
    return { value: { status: out.status, ok: out.status < 300, headers: {}, text: JSON.stringify(out.body) } }
  })
  on('agent.list', () => ({ value: w.agents.map(id => ({ id })) }))
  on('session.send', (_: any, e: any) => { w.sent.push(e); return { isDelivered: true } })
  on('prompt.submit', (_: any, e: any) => { w.submitted.push(e); return { text: e.text } })
  on('ui.log', (_: any, e: any) => { w.logs.push(String(e.text ?? JSON.stringify(e))); return { value: undefined } })
  return { w, clock }
}

async function start($: any, interactive = true, surface: string | null = interactive ? 'terminal' : null) {
  await $.session.start({ cwd: '/', surface, isInteractive: interactive })
}

async function state($: any): Promise<string> {
  const r: any = await $.command.run({ command: 'teamster-waker', args: '' })
  return String(r?.text ?? JSON.stringify(r))
}

const polls = (w: World) => w.fetches.filter(f => f.url.endsWith('/subscribe') && !f.body?.bye)
const acks = (w: World) => w.fetches.filter(f => f.url.endsWith('/subscribe/ack'))
const wake = (o: Record<string, unknown>) => ({ wake_id: 'w1', kind: 'agent', session_id: 'sid-1', agent_id: 'amate-1', text: '[mailbox] check in', attempt: 1, ack_nonce: 'n1', ...o })

test('headless: a -p run never reads anything and never dials', async ($, on) => {
  const { w, clock } = setup(on)
  await start($, false)
  await clock.advance(10 * 60 * 1000)
  expect(w.fetches.length).toBe(0)
  expect(w.reads.length).toBe(0)
  expect(w.settingsReads).toBe(0)
})

test('headless is read from isInteractive, not from the deprecated surface', async ($, on) => {
  const { w, clock } = setup(on)
  await start($, false, 'terminal')
  await clock.advance(10 * 60 * 1000)
  expect(w.fetches.length).toBe(0)
})

test('interactive: control arm for the headless gate dials', async ($, on) => {
  const { w, clock } = setup(on)
  await start($, true)
  await clock.advance(3000)
  expect(polls(w).length).toBeGreaterThan(0)
})

test('dial shape: bearer token, derived URL, session, interactive true', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(3000)
  const p = polls(w)[0]
  expect(p.url).toBe('http://h:1/subscribe')
  expect(p.auth).toBe('Bearer tok-AAAA-0123456789')
  expect(p.body.session).toBe('sid-1')
  expect(p.body.client.interactive).toBe(true)
  expect(p.body.hold_ms).toBe(20000)
})

test('no silent fallback: no data dir means no read of any path and no dial', async ($, on) => {
  const { w, clock } = setup(on, { env: { TEAMSTER_HOOK_SERVER_URL: 'http://h:1/event' } })
  await start($)
  await clock.advance(3000)
  expect(w.reads.length).toBe(0)
  expect(w.fetches.length).toBe(0)
  expect(await state($)).toContain('no_credential_path')
})

test('no silent fallback: no hub url means no dial', async ($, on) => {
  const { w, clock } = setup(on, { env: { TEAMSTER_DATA_DIR: '/d' } })
  await start($)
  await clock.advance(3000)
  expect(w.fetches.length).toBe(0)
  expect(await state($)).toContain('no_hub_url')
})

test('a missing credential file is not-yet: no dial, then it appears and the mod dials', async ($, on) => {
  const { w, clock } = setup(on, { files: {} })
  await start($)
  await clock.advance(9000)
  expect(w.fetches.length).toBe(0)
  expect(await state($)).toContain('credential_')
  w.files['/d/subscribe/sid-1.tok'] = 'tok-LATE-0123456789'
  await clock.advance(3000)
  expect(polls(w).length).toBeGreaterThan(0)
  expect(polls(w)[0].auth).toBe('Bearer tok-LATE-0123456789')
})

test('the session id is never cached: after /clear the next dial uses the new id and its file', async ($, on) => {
  const { w, clock } = setup(on)
  w.files['/d/subscribe/sid-2.tok'] = 'tok-TWO-0123456789'
  await start($)
  await clock.advance(3000)
  expect(polls(w)[0].body.session).toBe('sid-1')
  w.sid = 'sid-2'
  w.fetches.length = 0
  await clock.advance(6000)
  const p = polls(w)
  expect(p.length).toBeGreaterThan(0)
  expect(p[p.length - 1].body.session).toBe('sid-2')
  expect(p[p.length - 1].auth).toBe('Bearer tok-TWO-0123456789')
})

test('the credential is never cached: a rotated file is used on the next dial', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(3000)
  w.files['/d/subscribe/sid-1.tok'] = 'tok-ROTATED-0123456789'
  await clock.advance(3000)
  const p = polls(w)
  expect(p[p.length - 1].auth).toBe('Bearer tok-ROTATED-0123456789')
})

test('401 means re-read: the next dial presents the file as it is now', async ($, on) => {
  let first = true
  const { w, clock } = setup(on, {
    hub: r => {
      if (first) { first = false; return { status: 401, body: { error: 'unauthenticated' } } }
      return { status: 200, body: POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(await state($)).toContain('credential_rejected')
  w.files['/d/subscribe/sid-1.tok'] = 'tok-NEW-0123456789'
  await clock.advance(3000)
  const p = polls(w)
  expect(p[p.length - 1].auth).toBe('Bearer tok-NEW-0123456789')
  expect(await state($)).toContain('connected')
})

test('a 401 on an unchanged file is retried: hookd installs the file before it registers the secret', async ($, on) => {
  let n = 0
  const { w, clock } = setup(on, {
    hub: () => (++n <= 2 ? { status: 401, body: { error: 'unauthenticated' } } : { status: 200, body: POLL_OK }),
  })
  await start($)
  await clock.advance(3000)
  expect(await state($)).toContain('credential_rejected')
  await clock.advance(3000)
  await clock.advance(3000)
  expect(polls(w).length).toBeGreaterThanOrEqual(3)
  expect(new Set(polls(w).map(p => p.auth)).size).toBe(1)
  expect(await state($)).toContain('connected')
})

test('slot_stale_generation means re-read and retry soon, and is not an error state', async ($, on) => {
  let n = 0
  const { w, clock } = setup(on, {
    hub: () => (++n === 1 ? { status: 409, body: { error: 'slot_stale_generation' } } : { status: 200, body: POLL_OK }),
  })
  await start($)
  await clock.advance(3000)
  expect(await state($)).toBe('teamster waker: credential_stale')
  expect(w.logs.length).toBe(0)
  w.files['/d/subscribe/sid-1.tok'] = 'tok-NEWGEN-0123456789'
  await clock.advance(3000)
  const p = polls(w)
  expect(p.length).toBeGreaterThanOrEqual(2)
  expect(p[p.length - 1].auth).toBe('Bearer tok-NEWGEN-0123456789')
  expect(await state($)).toContain('connected')
})

for (const [status, error, want] of [
  [403, 'not_hub_local', 'refused_not_hub_local'],
  [403, 'session_mismatch', 'refused_session_mismatch'],
  [409, 'slot_held', 'refused_slot_held'],
  [503, 'credentials_unavailable', 'hub_credentials_unavailable'],
] as const) {
  test(`${status} ${error} is its own reported state and backs off`, async ($, on) => {
    const { w, clock } = setup(on, { hub: () => ({ status, body: { error } }) })
    await start($)
    await clock.advance(3000)
    expect(await state($)).toBe(`teamster waker: ${want}`)
    const n = polls(w).length
    await clock.advance(9000)
    expect(polls(w).length).toBe(n)
  })
}

test('an unreachable hub is reported and retried later', async ($, on) => {
  const { w, clock } = setup(on, { hub: () => 'throw' })
  await start($)
  await clock.advance(3000)
  expect(await state($)).toContain('hub_unreachable')
})

test('hub says stop (non_interactive): the mod stays quiet for a long time', async ($, on) => {
  const { w, clock } = setup(on, { hub: () => ({ status: 200, body: { enabled: false, stop: true, reason: 'non_interactive', next_in_ms: 300000 } }) })
  await start($)
  await clock.advance(3000)
  const n = polls(w).length
  await clock.advance(50000)
  expect(polls(w).length).toBe(n)
  expect(await state($)).toContain('hub_non_interactive')
})

test('an agent wake is sent to that agent and acked with the nonce it carried', async ($, on) => {
  let given = false
  const { w, clock } = setup(on, {
    hub: r => {
      if (r.url.endsWith('/subscribe') && !given) { given = true; return { status: 200, body: { ...POLL_OK, wakes: [wake({})] } } }
      return { status: 200, body: r.url.endsWith('/ack') ? { accepted: 1 } : POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(w.sent.length).toBe(1)
  expect(w.sent[0].to).toBe('amate-1')
  expect(w.sent[0].text).toBe('[mailbox] check in')
  const a = acks(w)
  expect(a.length).toBe(1)
  expect(a[0].body.acks).toEqual([{ wake_id: 'w1', ack_nonce: 'n1', delivered: true }])
  expect(a[0].auth).toBe('Bearer tok-AAAA-0123456789')
})

test('an agent not in the list is not sent to, and the ack says why without being destructive wording', async ($, on) => {
  let given = false
  const { w, clock } = setup(on, {
    agents: [],
    hub: r => {
      if (r.url.endsWith('/subscribe') && !given) { given = true; return { status: 200, body: { ...POLL_OK, wakes: [wake({})] } } }
      return { status: 200, body: r.url.endsWith('/ack') ? { accepted: 1 } : POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(w.sent.length).toBe(0)
  expect(acks(w)[0].body.acks[0]).toEqual({ wake_id: 'w1', ack_nonce: 'n1', delivered: false, reason: 'agent_not_found' })
})

test('a wake for another session is refused, not injected', async ($, on) => {
  let given = false
  const { w, clock } = setup(on, {
    hub: r => {
      if (r.url.endsWith('/subscribe') && !given) { given = true; return { status: 200, body: { ...POLL_OK, wakes: [wake({ session_id: 'someone-else', kind: 'session' })] } } }
      return { status: 200, body: r.url.endsWith('/ack') ? { accepted: 1 } : POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(w.sent.length).toBe(0)
  expect(w.submitted.length).toBe(0)
  expect(acks(w)[0].body.acks[0].reason).toBe('session_mismatch')
})

test('a session wake submits a prompt', async ($, on) => {
  let given = false
  const { w, clock } = setup(on, {
    hub: r => {
      if (r.url.endsWith('/subscribe') && !given) { given = true; return { status: 200, body: { ...POLL_OK, wakes: [wake({ kind: 'session', agent_id: undefined })] } } }
      return { status: 200, body: r.url.endsWith('/ack') ? { accepted: 1 } : POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(w.submitted.length).toBe(1)
  expect(w.submitted[0].text).toBe('[mailbox] check in')
  expect(w.sent.length).toBe(0)
})

test('a re-offered wake is acked again with the new nonce and not sent twice', async ($, on) => {
  let n = 0
  const { w, clock } = setup(on, {
    hub: r => {
      if (r.url.endsWith('/subscribe')) {
        n++
        if (n === 1) return { status: 200, body: { ...POLL_OK, wakes: [wake({ ack_nonce: 'n1' })] } }
        if (n === 2) return { status: 200, body: { ...POLL_OK, wakes: [wake({ ack_nonce: 'n2', attempt: 2 })] } }
      }
      return { status: 200, body: r.url.endsWith('/ack') ? { accepted: 1 } : POLL_OK }
    },
  })
  await start($)
  await clock.advance(3000)
  expect(w.sent.length).toBe(1)
  expect(acks(w).map(a => a.body.acks[0].ack_nonce)).toEqual(['n1', 'n2'])
  expect(acks(w)[1].body.acks[0].delivered).toBe(true)
})

test('session.end is not terminal: after a clear the mod keeps dialing, and says goodbye for the old id', async ($, on) => {
  const { w, clock } = setup(on)
  w.files['/d/subscribe/sid-2.tok'] = 'tok-TWO-0123456789'
  await start($)
  await clock.advance(3000)
  await $.session.end({ reason: 'clear', sessionId: 'sid-1' })
  const bye = w.fetches.filter(f => f.body?.bye)
  expect(bye.length).toBe(1)
  expect(bye[0].body.session).toBe('sid-1')
  expect(bye[0].body.client.interactive).toBe(true)
  w.sid = 'sid-2'
  w.fetches.length = 0
  await clock.advance(6000)
  const p = polls(w)
  expect(p.length).toBeGreaterThan(0)
  expect(p[p.length - 1].body.session).toBe('sid-2')
})

test('the credential never appears in the reported state or the log', async ($, on) => {
  const { w, clock } = setup(on, { hub: () => ({ status: 401, body: { error: 'unauthenticated' } }) })
  await start($)
  await clock.advance(3000)
  const s = await state($)
  expect(s).not.toContain('tok-AAAA')
  expect(w.logs.join('\n')).not.toContain('tok-AAAA')
})

test('every request carries one stable per-instance id, since a mod cannot learn its pid', async ($, on) => {
  const { w, clock } = setup(on)
  await start($)
  await clock.advance(9000)
  await $.session.end({ reason: 'clear', sessionId: 'sid-1' })
  const ids = new Set(w.fetches.map(f => f.body.client.instance))
  expect(w.fetches.length).toBeGreaterThan(2)
  expect(ids.size).toBe(1)
  expect([...ids][0]).toMatch(/^[0-9a-f]{32}$/)
})
