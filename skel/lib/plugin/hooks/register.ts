import type { Register } from 'claude-code'

const MOD_VERSION = '0.1.0'
// Which mod instance this is. A mod cannot learn its pid, so identity is a random id fixed at module load; it changes on a reload or a new process, never within one.
const INSTANCE = Array.from({ length: 4 }, () => Math.floor(Math.random() * 0x100000000).toString(16).padStart(8, '0')).join('')
const TICK_MS = 3000
const HOLD_MS = 20000
const BYE_BUDGET_MS = 1500
const DONE_MAX = 200
const PENDING_ACKS_MAX = 50

type Outcome = { delivered: boolean; reason: string }
type Ack = { wake_id: string; ack_nonce: string; delivered: boolean; reason?: string }

// Set once at session.start. Interactivity is a property of the process, so
// unlike the session id and the credential it is safe to keep.
let interactive = false
let state = 'starting'
let notBefore = 0
let pumping = false
const done = new Map<string, Outcome>()
const running = new Set<string>()
let pendingAcks: Ack[] = []

const LOUD = new Set([
  'credential_rejected', 'credential_unreadable', 'credential_malformed',
  'refused_not_hub_local', 'refused_session_mismatch', 'refused_slot_held',
  'hub_credentials_unavailable', 'hub_unreachable',
])

function setState($: any, next: string) {
  if (next === state) return
  state = next
  if (LOUD.has(next)) $.ui.log(`teamster waker: ${next}`)
}

function hubBase(url: string): string {
  const u = url.replace(/\/+$/, '')
  return u.endsWith('/event') ? u.slice(0, -'/event'.length) : u
}

async function post($: any, url: string, token: string, body: unknown) {
  const r = await $.http.fetch(url, {
    method: 'POST',
    headers: { 'content-type': 'application/json', authorization: `Bearer ${token}` },
    body: JSON.stringify(body),
  })
  let j: any = {}
  try { j = r.text ? JSON.parse(r.text) : {} } catch (x) { void x }
  return { status: r.status as number, j }
}

// What the mod needs to dial, read fresh every time: the session id changes on
// /clear with no session.start, and the credential file is replaced on rotation.
async function context($: any, sessionId?: string): Promise<
  { ok: true; sid: string; token: string; base: string } | { ok: false; why: string }> {
  const sid = sessionId ?? String(await $.session.id())
  const env: any = await $.settings.read({ key: 'env' })
  const dataDir = env?.TEAMSTER_DATA_DIR
  if (!dataDir) return { ok: false, why: 'no_credential_path' }
  const hub = env?.TEAMSTER_HOOK_SERVER_URL
  if (!hub) return { ok: false, why: 'no_hub_url' }
  let raw: string
  try {
    raw = String(await $.fs.read(`${String(dataDir).replace(/\/+$/, '')}/subscribe/${sid}.tok`))
  } catch (x) {
    const m = String(x)
    return { ok: false, why: m.includes('ENOENT') ? 'no_credential_yet' : /EACCES|EPERM/.test(m) ? 'credential_unreadable' : 'credential_read_error' }
  }
  const token = raw.trim()
  if (!token || /\s/.test(token)) return { ok: false, why: 'credential_malformed' }
  return { ok: true, sid, token, base: hubBase(String(hub)) }
}

async function deliver($: any, w: any, sid: string): Promise<Outcome> {
  if (w.session_id !== sid) return { delivered: false, reason: 'session_mismatch' }
  try {
    if (w.kind === 'agent') {
      if (!w.agent_id) return { delivered: false, reason: 'no_agent_id' }
      const agents: any[] = await $.agent.list()
      if (!agents.some(a => a?.id === w.agent_id)) return { delivered: false, reason: 'agent_not_found' }
      const r: any = await $.session.send({ to: { agentId: w.agent_id }, text: w.text })
      return r?.isDelivered === true ? { delivered: true, reason: '' } : { delivered: false, reason: String(r?.reason ?? 'send_refused') }
    }
    if (w.kind === 'session') {
      await $.prompt.submit({ text: w.text })
      return { delivered: true, reason: '' }
    }
    return { delivered: false, reason: 'unknown_kind' }
  } catch (x) {
    return { delivered: false, reason: 'send_error' }
  }
}

async function handleWakes($: any, c: { sid: string; token: string; base: string }, wakes: any[]) {
  const acks: Ack[] = []
  for (const w of wakes) {
    if (!w?.wake_id || running.has(w.wake_id)) continue
    let out = done.get(w.wake_id)
    if (!out) {
      running.add(w.wake_id)
      try { out = await deliver($, w, c.sid) } finally { running.delete(w.wake_id) }
      done.set(w.wake_id, out)
      if (done.size > DONE_MAX) done.delete(done.keys().next().value as string)
    }
    acks.push({ wake_id: w.wake_id, ack_nonce: String(w.ack_nonce ?? ''), delivered: out.delivered, ...(out.reason ? { reason: out.reason } : {}) })
  }
  if (!acks.length) return
  try {
    const r = await post($, `${c.base}/subscribe/ack`, c.token, { session: c.sid, client: clientInfo(), acks })
    if (r.status !== 200) pendingAcks = pendingAcks.concat(acks).slice(-PENDING_ACKS_MAX)
  } catch (x) {
    pendingAcks = pendingAcks.concat(acks).slice(-PENDING_ACKS_MAX)
  }
}

function clientInfo() {
  return { kind: 'cc-mod', version: MOD_VERSION, instance: INSTANCE, interactive: true }
}

// One held poll. Returns true when the caller should dial again at once.
async function step($: any): Promise<boolean> {
  const c = await context($)
  const t0 = Number(await $.clock.now())
  let base = t0
  const later = (ms: number) => { notBefore = base + ms }
  if (!c.ok) {
    setState($, c.why)
    later(c.why === 'no_credential_path' || c.why === 'no_hub_url' ? 60000 : 0)
    return false
  }
  const acks = pendingAcks
  pendingAcks = []
  let r: { status: number; j: any }
  try {
    r = await post($, `${c.base}/subscribe`, c.token, { session: c.sid, client: clientInfo(), hold_ms: HOLD_MS, acks })
  } catch (x) {
    base = Number(await $.clock.now())
    pendingAcks = acks.concat(pendingAcks).slice(-PENDING_ACKS_MAX)
    setState($, 'hub_unreachable')
    later(10000)
    return false
  }
  base = Number(await $.clock.now())
  const err = String(r.j?.error ?? '')
  if (r.status === 401) { setState($, 'credential_rejected'); later(1000); return false }
  if (r.status === 403) {
    setState($, err === 'not_hub_local' ? 'refused_not_hub_local' : 'refused_session_mismatch')
    later(err === 'not_hub_local' ? 300000 : 30000)
    return false
  }
  if (r.status === 409 && err === 'slot_stale_generation') { setState($, 'credential_stale'); later(1000); return false }
  if (r.status === 409) { setState($, `refused_${err || 'conflict'}`); later(30000); return false }
  if (r.status === 503) { setState($, 'hub_credentials_unavailable'); later(60000); return false }
  if (r.status !== 200) { setState($, `hub_status_${r.status}`); later(30000); return false }
  if (r.j?.stop || r.j?.enabled === false) {
    setState($, `hub_${r.j?.reason || 'stopped'}`)
    later(Math.max(Number(r.j?.next_in_ms) || 0, 60000))
    return false
  }
  setState($, 'connected')
  const wakes: any[] = Array.isArray(r.j?.wakes) ? r.j.wakes : []
  if (wakes.length) await handleWakes($, c, wakes)
  const tNow = Number(await $.clock.now())
  const wait = Math.max(Number(r.j?.next_in_ms) || 0, tNow - t0 < 1000 && !wakes.length ? 1000 : 0)
  notBefore = tNow + wait
  return wait === 0
}

async function pump($: any) {
  if (pumping) return
  pumping = true
  try {
    while ((await $.clock.now()) >= notBefore) {
      if (!(await step($))) break
    }
  } finally { pumping = false }
}

// Releases the hub's parked request so a normal exit is not held by it. Best
// effort and bounded; the session ending is not the mod ending (/clear and
// /resume continue the process under another id).
async function bye($: any, endedSessionId: string) {
  try {
    const c = await context($, endedSessionId)
    if (!c.ok) return
    await Promise.race([
      post($, `${c.base}/subscribe`, c.token, { session: c.sid, client: clientInfo(), bye: true }),
      $.clock.sleep(BYE_BUDGET_MS),
    ])
  } catch (x) { void x }
}

// Context reporter: replaces the deprecated subagentStatusLine. Interactive only, like the
// waker: $.http.fetch cannot be aborted and a -p process waits for its fetches before exiting.
// Every agent's totals come from $.agent.list(); the main conversation's
// category breakdown from $.session.usage() at each session.measure.
const REPORT_MS = 5000
// Below hookd's 60 s freshness window, so a quiet agent's row never ages out between posts.
const HEARTBEAT_MS = 30000
// hookd's /context has no write deadline, so every POST is bounded here; a timeout
// parks reporting briefly so a black-holed hub costs one timeout, not one per post.
// $.http.fetch cannot be aborted, so no new POST starts while a timed-out one is still
// outstanding.
const POST_TIMEOUT_MS = 2000
const HUB_BACKOFF_MS = 30000
const SENT_MAX = 500

let osHost = ''
let hostLookupFailed = false
let hubParkedUntil = 0
let abandonedFetch = false
let passChain: Promise<void> = Promise.resolve()
let passQueued = false
let passList: any[] | null = null
const sent = new Map<string, { sig: string; at: number }>()

function snake(name: string): string {
  return String(name).toLowerCase().replace(/[^a-z0-9]+/g, '_').replace(/^_+|_+$/g, '')
}

async function resolveHost($: any, env: any): Promise<string> {
  if (env?.TEAMSTER_HOST) return String(env.TEAMSTER_HOST)
  if (osHost || hostLookupFailed) return osHost
  try {
    const r: any = await $.process.run(['hostname', '-s'], { timeoutMs: 2000 })
    const h = String(r?.stdout ?? '').trim().split('.')[0]
    if (r?.exitCode === 0 && h) osHost = h
  } catch (x) { void x }
  hostLookupFailed = !osHost
  return osHost
}

async function reportTarget($: any): Promise<{ url: string; host: string } | null> {
  const env: any = await $.settings.read({ key: 'env' })
  const hub = env?.TEAMSTER_HOOK_SERVER_URL
  if (!hub) return null
  // No host means no row hookd could attribute; post nothing rather than invent one.
  const h = await resolveHost($, env)
  return h ? { url: `${hubBase(String(hub))}/context`, host: h } : null
}

// True only when hookd stored the report; a skipped one (agent not in the roster yet) is retried.
async function postContext($: any, url: string, body: unknown): Promise<boolean> {
  try {
    if (abandonedFetch || Number(await $.clock.now()) < hubParkedUntil) return false
    const timedOut = {}
    const f: Promise<any> = $.http.fetch(url, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
    const r: any = await Promise.race([f, $.clock.sleep(POST_TIMEOUT_MS).then(() => timedOut)])
    if (r === timedOut) {
      abandonedFetch = true
      const clear = () => { abandonedFetch = false }
      f.then(clear, clear)
      hubParkedUntil = Number(await $.clock.now()) + HUB_BACKOFF_MS
      return false
    }
    if (r?.status !== 200) return false
    try { return JSON.parse(r.text || '{}')?.status !== 'skipped' } catch (x) { return true }
  } catch (x) { return false }
}

function agentBody(a: any, sid: string, h: string) {
  const size = Number(a.contextWindowSize) || 0
  const tokens = Number(a.tokenCount) || 0
  const name = a.name || String(a.teammateId ?? '').split('@')[0] || ''
  return {
    session_id: sid,
    host: h,
    agent_id: String(a.id),
    agent_name: name ? '@' + name : '',
    source: 'mod',
    context_window_size: size,
    used_percentage: size > 0 ? Math.round((10000 * tokens) / size) / 100 : 0,
    total_input_tokens: tokens,
    model: String(a.model ?? ''),
    statusline_json: JSON.stringify({ status: a.status ?? '', taskStatus: a.taskStatus ?? '', kind: a.kind ?? '', type: a.type ?? '' }),
  }
}

// Agents in a pane of their own carry no model or window here; they report from their own process.
async function reportAgentsOnce($: any, listed: any[] | null) {
  try {
    const agents: any[] = listed ?? await $.agent.list()
    const due = (Array.isArray(agents) ? agents : []).filter(a => a?.id && a.contextWindowSize != null)
    if (!due.length) return
    const now = Number(await $.clock.now())
    const t = await reportTarget($)
    if (!t) return
    const sid = String(await $.session.id())
    for (const a of due) {
      const b = agentBody(a, sid, t.host)
      const sig = `${sid}|${b.total_input_tokens}|${b.context_window_size}|${b.model}|${b.statusline_json}`
      const prev = sent.get(b.agent_id)
      if (prev && prev.sig === sig && now - prev.at < HEARTBEAT_MS) continue
      if (!(await postContext($, t.url, b))) continue
      sent.set(b.agent_id, { sig, at: now })
      if (sent.size > SENT_MAX) sent.delete(sent.keys().next().value as string)
    }
  } catch (x) { void x }
}

// Runs one pass at a time; a call made during a pass gets one more pass after it, so a
// final reading asked for mid-tick is never dropped. A caller holding a listing taken at
// the moment that matters passes it in; the next pass reports that listing.
function reportAgents($: any, listed: any[] | null = null): Promise<void> {
  if (listed) passList = listed
  if (passQueued) return passChain
  passQueued = true
  passChain = passChain.then(() => {
    passQueued = false
    const l = passList
    passList = null
    return reportAgentsOnce($, l)
  })
  return passChain
}

function breakdownBody(b: any, measuredAt: string) {
  const categories = (Array.isArray(b?.categories) ? b.categories : []).map((c: any) => ({
    name: c?.kind === 'free' ? 'free' : snake(c?.name ?? ''),
    tokens: Number(c?.tokens) || 0,
    kind: String(c?.kind ?? ''),
  }))
  return {
    source: 'engine',
    measured_at: measuredAt,
    window: Number(b?.rawMaxTokens ?? b?.maxTokens) || 0,
    total_tokens: Number(b?.totalTokens) || 0,
    ...(b?.autoCompactThreshold != null ? { autocompact_threshold: Number(b.autoCompactThreshold) } : {}),
    categories,
  }
}

async function reportLead($: any) {
  try {
    const u: any = await $.session.usage({ breakdown: 'summary' })
    const c = u?.context
    if (c?.tokens == null || !c?.window) return
    const t = await reportTarget($)
    if (!t) return
    const sid = String(await $.session.id())
    const at = new Date(Number(await $.clock.now())).toISOString()
    await postContext($, t.url, {
      session_id: sid,
      host: t.host,
      agent_name: '',
      source: 'mod',
      context_window_size: Number(c.window),
      used_percentage: Number(c.percent ?? 0),
      total_input_tokens: Number(c.tokens),
      ...(c.breakdown ? { context_breakdown: breakdownBody(c.breakdown, at) } : {}),
    })
  } catch (x) { void x }
}

export const register: Register = (on: any) => {
  on('session.start', async ($: any, e: any, next: any) => {
    interactive = e.isInteractive === true
    if (!interactive) {
      state = 'headless'
      return next(e)
    }
    try { $.clock.every(REPORT_MS, () => void reportAgents($)) } catch (x) { void x }
    await $.command.register({ name: 'teamster-waker', description: 'Show the Teamster mailbox waker state' })
    $.clock.every(TICK_MS, () => void pump($))
    return next(e)
  })

  on('session.end', async ($: any, e: any, next: any) => {
    if (interactive && e.sessionId) await bye($, String(e.sessionId))
    return next(e)
  })

  // A finished subagent's last reading: the listing is taken before its report is delivered,
  // while the agent is still listed; only the POST runs after delivery.
  on('agent.report', async ($: any, e: any, next: any) => {
    if (!interactive) return next(e)
    let listed: any[] | null = null
    try { listed = await $.agent.list() } catch (x) { void x }
    void reportAgents($, Array.isArray(listed) ? listed : null)
    return next(e)
  })

  on('turn.complete', async ($: any, e: any, next: any) => {
    const r = await next(e)
    if (interactive && e?.agentId) void reportAgents($)
    return r
  })

  on('session.measure', async ($: any, e: any, next: any) => {
    const r = await next(e)
    if (interactive && Array.isArray(e?.changed) && e.changed.includes('context')) void reportLead($)
    return r
  })

  on('command.run', { command: 'teamster-waker' }, async () => ({ text: `teamster waker: ${state}` }))
}
