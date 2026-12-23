// Requests to RigPool: API key, JSON and the event stream.

const KEY = 'rigpool.key'
// The server is asked again if nothing at all has arrived for this long. A
// connection that broke silently, such as after standby, would hang forever.
const SILENCE = 45_000
const TIMEOUT = 15_000

let key = sessionStorage.getItem(KEY) ?? ''
let asking = null
let ask

// onKeyNeeded sets the function that asks the person for the API key. It gets
// true if the key used so far was wrong.
export function onKeyNeeded(fn) { ask = fn }

// ApiError carries a message for the person. Status 0 means no answer at all.
export class ApiError extends Error {
  constructor(status, message) {
    super(message)
    this.status = status
  }
}

export const get = (path, signal) => json('GET', path, undefined, signal)
export const post = (path, body) => json('POST', path, body)

async function json(method, path, body, signal) {
  const res = await request(method, path, body, () =>
    AbortSignal.any([AbortSignal.timeout(TIMEOUT), ...(signal ? [signal] : [])]))
  try {
    const text = await res.text()
    return text ? JSON.parse(text) : null
  } catch {
    throw unreachable()
  }
}

async function request(method, path, body, signal) {
  for (;;) {
    const used = key
    const headers = {}
    // Header values are bytes, the server compares them as UTF-8.
    if (used) headers.Authorization = 'Bearer ' + String.fromCharCode(...new TextEncoder().encode(used))
    let res
    try {
      res = await fetch(path, { method, headers, body: body && JSON.stringify(body), signal: signal(), cache: 'no-store' })
    } catch {
      throw unreachable()
    }
    if (res.status === 401) {
      if (used === key) await newKey(used !== '')
      continue
    }
    if (!res.ok) {
      const reply = await res.json().catch(() => null)
      throw new ApiError(res.status, reply?.error?.message ?? `RigPool meldet Fehler ${res.status}.`)
    }
    return res
  }
}

function unreachable() { return new ApiError(0, 'RigPool ist nicht erreichbar.') }

// Requests that fail at the same time share one question.
function newKey(wrong) {
  asking ??= ask(wrong).then(answer => {
    key = answer
    sessionStorage.setItem(KEY, key)
    asking = null
  })
  return asking
}

// events yields the server-sent events of path as {event, data} until the
// connection ends. EventSource cannot send an Authorization header.
export async function* events(path, signal) {
  const own = new AbortController()
  let timer
  const alive = (limit = SILENCE) => {
    clearTimeout(timer)
    timer = setTimeout(() => own.abort(), limit)
  }
  try {
    alive(TIMEOUT) // the stream begins at once
    const res = await request('GET', path, undefined, () => AbortSignal.any([signal, own.signal]))
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
    for (let rest = ''; ;) {
      alive()
      let chunk
      try {
        chunk = await reader.read()
      } catch {
        throw unreachable()
      }
      if (chunk.done) return
      const blocks = (rest + chunk.value).split(/\r?\n\r?\n/)
      rest = blocks.pop()
      for (const block of blocks) {
        const e = parse(block)
        if (e) yield e
      }
    }
  } finally {
    clearTimeout(timer)
    own.abort()
  }
}

function parse(block) {
  let event = 'message'
  const data = []
  for (const line of block.split(/\r?\n/)) {
    const [, field, value] = /^([^:]*):? ?(.*)$/.exec(line)
    if (field === 'event') event = value
    if (field === 'data') data.push(value)
  }
  return data.length ? { event, data: JSON.parse(data.join('\n')) } : null
}
