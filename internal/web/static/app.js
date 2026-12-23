import { ApiError, events, get, onKeyNeeded, post } from './api.js'
import { answer, clock, count, el, english, question, stepItems, stepsDone, trace } from './messages.js'

const $ = id => document.getElementById(id)
const main = $('main'), log = $('log'), line = $('line'), liveText = $('live'), steps = $('steps'), ready = $('ready')
const input = $('input'), liveOn = $('live-on'), askCard = $('ask')

const OFFLINE = 'RigPool ist nicht erreichbar. Läuft es auf dem Hauptrechner noch? Die Seite versucht es weiter.'
// Under this name the browser keeps the chat that was on the screen last. An id
// counts only once the server knows it: any link can lead here with a wrong one.
const LAST = 'rigpool.chat'
const LOST = 'Den bisherigen Chat gibt es auf dem Hauptrechner nicht mehr. Hier beginnt ein neuer, das Modell kennt das Vorherige nicht.'

const BUSY = 'Erst die laufende Aufgabe stoppen, dann einen neuen Chat beginnen.'

// Wording of confirmations: question, consent, refusal.
const CONFIRM = {
  delete: ['Löschen erlauben?', 'Löschen', 'Nicht löschen'],
  install: ['Installation erlauben?', 'Installieren', 'Nicht installieren'],
  send: ['Senden erlauben?', 'Senden', 'Nicht senden'],
  network: ['Netzwerkzugriff erlauben?', 'Zugriff erlauben', 'Nicht erlauben'],
}

let chat = ''        // id on the server, empty until the first message
let shown = 0        // messages of this chat on the page
let task = null      // latest state from the server
let startedAt = 0    // of the task, on this browser's clock
let offline = false
let following = 0    // number of the current follow loop, older ones end themselves
let connection       // AbortController of its requests
let wake = () => {}  // ends its pause

const running = () => task?.phase === 'running' || task?.phase === 'waiting'
const path = rest => `/rigpool/chats/${chat}${rest}`

// ---- In step with the server ----

// follow shows the chat until its task has ended. It begins by loading the chat,
// also after every action and every break. Only the server knows all of it,
// because another tab may have gone on with the chat.
async function follow() {
  stopFollowing()
  const mine = following
  const current = () => mine === following
  for (let pause = 500; ;) {
    connection = new AbortController()
    let loaded = false
    try {
      const c = await get(path(''), connection.signal)
      if (!current()) return
      loaded = true
      setOffline(false)
      if (!document.hidden) localStorage.setItem(LAST, chat)
      // The last question is being answered anew.
      if (c.task?.id !== task?.id && c.messages[shown]?.role !== 'user') log.querySelector('.partial:last-child')?.remove()
      setTask(c.task)
      sync(c.messages)
      if (!running()) return
      pause = quiet ? 5000 : 500
      if (!quiet) {
        tabs.postMessage('')
        if (await listen(connection.signal, current)) return
      }
    } catch (e) {
      if (!(e instanceof ApiError)) throw e
      if (!current()) return
      if (e.status === 404) return lost()
      if (e.status) say(e.message)
      if (e.status && e.status < 500) return
      if (!loaded) {
        if (!e.status) setOffline(true)
        pause = Math.min(pause * 2, 10_000)
      }
    }
    await new Promise(done => { wake = done; setTimeout(done, pause) })
    if (!current()) return
  }
}

function stopFollowing() {
  following++
  connection?.abort()
}

// A browser opens six connections to RigPool at most, for all tabs together,
// and every event stream takes one. A tab in the background gives up its own as
// soon as another tab opens one. Then it only loads the chat now and then.
const tabs = new BroadcastChannel('rigpool')
let quiet = false

tabs.onmessage = () => {
  if (quiet || !document.hidden) return
  quiet = true
  if (running()) follow()
}
document.addEventListener('visibilitychange', () => {
  showTitle()
  if (document.hidden) return
  quiet = false
  if (chat) follow() // another tab may have gone on, or standby may have cut the stream
})

// listen shows the events of the running task. It returns true once the task
// has ended, false if the chat has to be loaded again.
async function listen(signal, current) {
  let finished = null
  let fresh = true // the first text after connecting is everything so far
  for await (const { event, data } of events(path(liveOn.checked ? '/events?live=1' : '/events'), signal)) {
    if (!current()) return true
    if (event === 'text') {
      if (fresh) clearLive()
      fresh = false
      keepBottom(() => {
        liveText.hidden = false
        const node = liveText.firstChild ?? liveText.appendChild(new Text())
        node.appendData(data.delta)
      })
    }
    if (event === 'answer') finished = data
    if (event === 'state') {
      if (data?.id !== task?.id) return false // another tab was faster
      setTask(data)
    }
    if (finished && task?.phase === 'done') {
      add([{ role: 'assistant', ...finished }])
      return true
    }
    if (!running() && task?.phase !== 'done') return true
  }
  return false
}

// sync adds the messages that are not on the page yet.
function sync(messages) {
  if (messages.length < shown) {
    log.replaceChildren()
    shown = 0
  }
  add(messages.slice(shown))
}

function add(messages) {
  if (!messages.length) return
  ready.hidden = true
  const isNew = shown > 0
  for (const m of messages) log.append(m.role === 'user' ? question(m.text) : answer(m.html))
  shown += messages.length
  const last = log.lastElementChild
  if (messages.at(-1).role === 'user') {
    if (pinned) toBottom()
    return
  }
  clearLive()
  if (isNew) last.classList.add('new')
  if (task?.phase === 'done' && task.steps?.length) last.querySelector('.text').before(trace(task))
  if (pinned) reveal(last)
  else showReady()
}

// lost starts a new chat after the server has forgotten this one. What is on
// the page stays readable.
function lost() {
  stopFollowing()
  forget()
  setTask(null)
  setChat('')
  log.append(el('p', 'break', LOST))
  toBottom()
}

function openChat(id) {
  stopFollowing()
  log.replaceChildren()
  ready.hidden = true
  toBottom()
  setTask(null)
  setChat(id)
  say('')
  if (id) follow()
}

function setChat(id) {
  chat = id
  shown = 0
  $('empty').hidden = id !== ''
  if (hashID() !== id) history.replaceState(null, '', id ? '#' + id : location.pathname)
}

function forget() {
  if (localStorage.getItem(LAST) === chat) localStorage.removeItem(LAST)
}

function hashID() { return /^#([\w-]+)$/.exec(location.hash)?.[1] ?? '' }

// ---- Actions ----

async function send(text) {
  say('')
  try {
    if (!chat) setChat((await post('/rigpool/chats')).id)
    const to = chat
    await post(path('/messages'), { text })
    if (chat !== to) return // another chat was opened meanwhile
    input.value = ''
    toBottom()
    focusInput()
  } catch (e) {
    // The message may have arrived all the same, or another tab was faster.
    failed(e)
  }
  if (chat) follow()
}

// act sends a request about the current task. It returns nothing on failure.
async function act(rest, body) {
  say('')
  try {
    return await post(path(rest), body)
  } catch (e) {
    failed(e)
  }
}

function failed(e) {
  if (!(e instanceof ApiError)) throw e
  if (e.status === 404) return lost()
  if (!e.status) setOffline(true)
  say(e.status ? e.message : 'Das kam vermutlich nicht an.')
}

// once keeps a handler from running twice at a time. The button is not
// disabled, because it would lose the keyboard focus.
function once(button, handler) {
  let busy = false
  return async event => {
    event.preventDefault()
    if (busy) return
    busy = true
    button.setAttribute('aria-busy', 'true')
    try {
      await handler()
    } finally {
      busy = false
      button.removeAttribute('aria-busy')
    }
  }
}

$('composer').addEventListener('submit', once($('send'), async () => {
  const text = input.value.trim()
  if (text && !running()) await send(text)
}))
input.addEventListener('keydown', e => {
  if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return
  e.preventDefault()
  $('composer').requestSubmit()
})
$('stop').addEventListener('click', once($('stop'), async () => {
  // The event stream may have died without a sign, for example in standby.
  if (await act('/stop')) follow()
}))
$('retry').addEventListener('click', once($('retry'), async () => {
  if (await act('/retry')) toBottom()
  if (chat) follow() // even after a failure, perhaps another tab was faster
}))
$('partial').addEventListener('click', once($('partial'), async () => {
  const before = task.id
  let text
  try {
    text = await get(path('/partial'))
  } catch (e) {
    return failed(e)
  }
  if (task?.id !== before) return
  clearLive()
  const e = answer(text.html)
  e.classList.add('partial', 'new')
  e.querySelector('.text').before(el('p', 'hint', 'Unvollständig'))
  log.append(e)
  showLine()
  $('retry').focus()
  reveal(e)
}))
$('new').addEventListener('click', () => {
  if (running()) return say(BUSY)
  forget()
  history.pushState(null, '', location.pathname) // the old chat stays one step back
  openChat('')
  input.focus()
})
liveOn.checked = localStorage.getItem('rigpool.live') === 'on'
liveOn.addEventListener('change', () => {
  localStorage.setItem('rigpool.live', liveOn.checked ? 'on' : 'off')
  if (!running()) return
  clearLive()
  follow()
})
steps.open = localStorage.getItem('rigpool.steps') !== 'closed'
steps.addEventListener('toggle', () => localStorage.setItem('rigpool.steps', steps.open ? 'open' : 'closed'))

// ---- Running task ----

const time = el('span', 'time')
let ticking

function setTask(next) {
  if (next && next.id !== task?.id) clearLive()
  if (next) {
    // Messages take differently long. The clock must not jump back for that.
    const start = performance.now() - next.elapsed_ms
    if (next.id !== task?.id || Math.abs(start - startedAt) > 1000) startedAt = start
  }
  const wasRunning = running()
  task = next
  $('send').disabled = running()
  keepBottom(() => {
    const focused = line.contains(document.activeElement)
    showLine()
    showSteps()
    if (focused) (line.querySelector('button:not([hidden])') ?? input).focus()
  })
  showAsk()
  tick()
  showTitle()
  if (message === BUSY && !running()) say('')
  if (wasRunning && task?.phase === 'done') announce('Antwort ist fertig')
  if (wasRunning && task?.phase === 'stopped') announce('Gestoppt')
  if (wasRunning && task?.phase === 'failed') askPool() // it is often the reason
}

function showLine() {
  const ended = task?.phase === 'stopped' || task?.phase === 'failed'
  line.hidden = !running() && !ended
  line.dataset.phase = task?.phase ?? ''
  $('stop').hidden = !running()
  $('retry').hidden = !ended
  $('partial').hidden = !ended || !task.partial || !!log.querySelector('.partial:last-child')
  $('partial').textContent = liveText.hidden ? 'Bisherigen Text anzeigen' : 'Text formatieren'
  $('error').textContent = task?.phase === 'failed' ? task.error || 'Die Aufgabe ist fehlgeschlagen.' : ''
  const slow = running() && task.slow
  $('slow').textContent = !slow ? '' : 'Dauert länger als üblich.' + (slow.pc ? ` Gerade dran: ${slow.pc}` : '')
  if (line.hidden) return

  if (ended) {
    $('status').textContent = `${task.phase === 'failed' ? 'Fehler' : 'Gestoppt'} nach ${clock(task.elapsed_ms)}`
    return
  }
  const parts = [task.phase === 'waiting' ? waitingFor() : task.status ? english(task.status) : 'Wartet']
  if (task.detail && task.phase === 'running') {
    const detail = el('span', 'detail', task.detail)
    detail.title = task.detail
    parts.push(detail)
  }
  announce(...parts.flatMap(p => [p.cloneNode?.(true) ?? p, ' ']))
  // Lines break between the parts, never before a dot.
  $('status').replaceChildren(...parts.flatMap(p => [el('span', 'part', p, ' ·'), ' ']),
    el('span', 'part', task.status ? `Schritt ${task.step} · ` : '', time))
}

function waitingFor() { return task.ask?.kind === 'confirm' ? 'Bestätigung nötig' : 'Antwort nötig' }

function tick() {
  clearTimeout(ticking)
  if (!running() || offline) return // without a connection nobody knows whether it still runs
  const ms = performance.now() - startedAt
  time.textContent = clock(ms)
  ticking = setTimeout(tick, 1005 - ms % 1000)
}

function showSteps() {
  const done = !task || task.phase === 'done' ? 0 : stepsDone(task)
  steps.hidden = !done
  if (!done) return
  steps.querySelector('summary').textContent = `${count(done)} fertig`
  const list = steps.querySelector('ol')
  list.replaceChildren(...stepItems(task))
  list.scrollTop = list.scrollHeight
}

// While the answer is out of sight, the tab tells how it stands.
function showTitle() {
  const what = task?.phase === 'waiting' ? 'Rückfrage'
    : running() ? task.status
    : document.hidden && task?.phase === 'done' ? 'Antwort fertig'
    : task?.phase === 'failed' ? 'Fehler' : ''
  document.title = what ? `${what} – RigPool` : 'RigPool'
}

// announce tells screen readers about a change. The visible line is no live
// region, it changes every second.
function announce(...what) {
  const e = el('span', '', ...what)
  if ($('announce').textContent !== e.textContent) $('announce').replaceChildren(e)
}

function clearLive() {
  liveText.hidden = true
  liveText.replaceChildren()
}

// ---- Confirmations and questions ----

let asked = ''    // id of the one on the page
let answered = '' // id of the last one that was answered
let askedAt = 0

function showAsk() {
  const ask = running() && task.ask && task.ask.id !== answered ? task.ask : null
  if ((ask?.id ?? '') === asked) return // keep what is being typed
  const focused = askCard.contains(document.activeElement)
  asked = ask?.id ?? ''
  askCard.hidden = !ask
  $('composer').hidden = !!ask
  if (!ask) {
    if (focused) focusInput()
    return
  }
  askedAt = performance.now()
  const text = $('ask-text')
  text.textContent = ask.text
  text.scrollTop = 0
  text.classList.toggle('long', text.scrollHeight > 60) // more than two lines
  $('ask-form').hidden = ask.kind === 'confirm'
  $('ask-input').value = ''
  if (ask.kind === 'confirm') {
    const [title, yes, no] = CONFIRM[ask.action] ?? ['Aktion erlauben?', 'Erlauben', 'Nicht erlauben']
    $('ask-title').textContent = title
    $('ask-options').replaceChildren(choice(no, 'main', false, ''), choice(yes, ask.action === 'delete' ? 'danger' : '', true, ''))
    $('ask-options').firstChild.focus()
    return
  }
  const options = ask.options ?? []
  $('ask-title').textContent = 'Rückfrage'
  $('ask-form').querySelector('label').textContent = options.length ? 'Andere Antwort' : 'Antwort'
  $('ask-options').replaceChildren(...options.map(o => choice(o, '', true, o)))
  askCard.focus()
}

function choice(label, cls, ok, text) {
  const button = el('button', cls, label)
  button.type = 'button'
  button.addEventListener('click', once(button, () => reply(ok, text)))
  return button
}

async function reply(ok, text) {
  // The card can appear in the middle of typing. Such a key must not decide.
  if (performance.now() - askedAt < 500) return
  const id = asked
  if (await act('/answer', { id, ok, text })) {
    answered = id
    showAsk()
    follow()
  }
}
$('ask-form').addEventListener('submit', once($('ask-form').querySelector('button'), async () => {
  const text = $('ask-input').value.trim()
  if (text) await reply(true, text)
}))

// ---- Frame ----

let message = ''

function say(text) {
  message = text
  showNotice()
}

function showNotice() {
  $('notice').textContent = [message, offline && OFFLINE].filter(Boolean).join(' ')
}

function setOffline(is) {
  if (is === offline) return
  offline = is
  document.body.classList.toggle('offline', offline)
  if (offline) showPool('failed', 'Nicht erreichbar', $('model').textContent)
  showNotice()
  tick()
  if (!offline) wake()
}

// Who has scrolled up to read is left alone.
let pinned = true
let lastTop = 0

function atBottom() { return main.scrollHeight - main.scrollTop - main.clientHeight < 40 }
main.addEventListener('scroll', () => {
  // The event comes late. By then the page may have grown, only moving up counts.
  pinned = atBottom() || pinned && main.scrollTop >= lastTop
  lastTop = main.scrollTop
  if (!ready.hidden) showReady()
})
new ResizeObserver(() => { if (pinned) toBottom() }).observe(main)

function toBottom() {
  main.scrollTop = main.scrollHeight
  lastTop = main.scrollTop
  pinned = true
}

function keepBottom(change) {
  change()
  if (pinned) toBottom()
}

// reveal shows the beginning of an answer, that is where reading starts.
function reveal(e) {
  e.scrollIntoView()
  lastTop = main.scrollTop
  pinned = atBottom()
}

// Who has scrolled up would not notice the answer, nothing else moves there.
function showReady() {
  ready.hidden = log.lastElementChild.getBoundingClientRect().top < main.getBoundingClientRect().bottom - 40
}
ready.addEventListener('click', () => {
  ready.hidden = true
  reveal(log.lastElementChild)
  main.focus({ preventScroll: true })
})

// On a touch screen the focus would open the keyboard.
function focusInput() {
  if (matchMedia('(pointer: fine)').matches) input.focus()
}

let askPool = () => {} // ends the pause between two looks at the pool

async function watchPool() {
  for (;;) {
    let pause = 5000
    try {
      const pool = await get('/rigpool/status')
      setOffline(false)
      showPool(pool.phase, pool.message, pool.model)
      if (pool.phase !== 'ready') pause = 1000
    } catch (e) {
      if (e.status) showPool('failed', e.message, $('model').textContent)
      else setOffline(true)
    }
    await new Promise(done => { askPool = done; setTimeout(done, pause) })
  }
}

function showPool(phase, text, model) {
  $('pool').dataset.phase = phase
  $('pool-state').textContent = text
  $('model').textContent = model
}

onKeyNeeded(wrong => new Promise(done => {
  $('key-error').textContent = wrong ? 'Dieser Schlüssel stimmt nicht.' : ''
  $('key').hidden = false
  document.body.classList.add('locked')
  $('key-input').focus()
  $('key').onsubmit = e => {
    e.preventDefault()
    const key = $('key-input').value.trim()
    if (!key) return
    $('key-input').value = ''
    $('key').hidden = true
    document.body.classList.remove('locked')
    done(key)
  }
}))

addEventListener('hashchange', () => { if (hashID() !== chat) openChat(hashID()) })
openChat(hashID() || (localStorage.getItem(LAST) ?? ''))
watchPool()
focusInput()
