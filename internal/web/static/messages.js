// Building blocks of the conversation.

// el creates an element. Strings become text, never markup.
export function el(tag, cls, ...children) {
  const e = document.createElement(tag)
  if (cls) e.className = cls
  e.append(...children)
  return e
}

export function question(text) {
  return el('section', 'question', el('h2', 'unseen', 'Frage'), el('p', '', text))
}

// answer shows HTML that the server has made from Markdown. There, raw HTML of
// the model has already become text, and dangerous links are gone.
export function answer(html) {
  const body = el('div', 'text')
  body.innerHTML = html
  for (const pre of body.querySelectorAll('pre')) addCodeHeader(pre)
  for (const table of body.querySelectorAll('table')) {
    const box = el('div', 'table')
    box.tabIndex = 0
    table.replaceWith(box)
    box.append(table)
  }
  return el('section', 'answer', el('h2', 'unseen', 'Antwort'), body)
}

function addCodeHeader(pre) {
  const copy = el('button', 'copy', 'Kopieren')
  copy.type = 'button'
  copy.addEventListener('click', async () => {
    copy.textContent = await copyText(pre.textContent) ? 'Kopiert' : 'Kopieren gesperrt'
    setTimeout(() => { copy.textContent = 'Kopieren' }, 2000)
  })
  const box = el('div', 'code')
  pre.replaceWith(box)
  pre.tabIndex = 0 // long lines scroll, also by keyboard
  box.append(el('div', 'code-head', el('span', '', pre.dataset.file || pre.dataset.lang || 'Code'), copy), pre)
}

async function copyText(text) {
  if (navigator.clipboard) {
    return navigator.clipboard.writeText(text).then(() => true, () => false)
  }
  // Browsers hide navigator.clipboard on plain HTTP, which is how other
  // devices in the LAN open this page.
  const area = el('textarea', 'unseen')
  const before = document.activeElement
  area.value = text
  document.body.append(area)
  area.select()
  const ok = document.execCommand('copy')
  area.remove()
  before?.focus()
  return ok
}

export const stepsDone = task => task.step - (task.status ? 1 : 0)

// stepItems lists the finished steps. Of very many the server only sends the latest.
export function stepItems(task) {
  const earlier = stepsDone(task) - task.steps.length
  return [
    ...(earlier ? [el('li', '', `${earlier} frühere`)] : []),
    ...task.steps.map(s => el('li', '',
      english(s.status),
      el('span', 'detail', s.detail ?? ''),
      el('span', 'ms', duration(s.ms)))),
  ]
}

// trace is the closed list of steps above a finished answer.
export function trace(task) {
  return el('details', 'steps',
    el('summary', '', `${count(task.step)} in ${clock(task.elapsed_ms)}`),
    el('ol', '', ...stepItems(task)))
}

export const count = n => n === 1 ? '1 Schritt' : `${n} Schritte`

// english marks a status label, so that screen readers pronounce it properly.
export function english(text) {
  const e = el('span', '', text)
  e.lang = 'en'
  return e
}

export function clock(ms) {
  const s = Math.floor(ms / 1000)
  const two = n => String(n).padStart(2, '0')
  return s < 3600
    ? `${Math.floor(s / 60)}:${two(s % 60)}`
    : `${Math.floor(s / 3600)}:${two(Math.floor(s / 60) % 60)}:${two(s % 60)}`
}

function duration(ms) {
  if (ms >= 60_000) return clock(ms)
  return (ms / 1000).toLocaleString('de', { maximumFractionDigits: ms < 9950 ? 1 : 0 }) + ' s'
}
