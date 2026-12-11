// T00 临时取数脚本（仅本机验证用，不入库、不参与构建）
// 用 CDP 连上 Edge/WebView2 的调试端口：先授予 http://127.0.0.1:4173 的麦克风权限，
// 再重载 spike 页，收集 console 里的 [spike] 结论。
const http = require('http')

const PORT = Number(process.argv[2] || 9222)
const SECONDS = Number(process.argv[3] || 40)
const ORIGIN = process.argv[4] || 'http://127.0.0.1:4173'

function getJSON(path) {
  return new Promise((resolve, reject) => {
    http.get({ host: '127.0.0.1', port: PORT, path }, (res) => {
      let body = ''
      res.on('data', (d) => { body += d })
      res.on('end', () => {
        try { resolve(JSON.parse(body)) } catch (e) { reject(e) }
      })
    }).on('error', reject)
  })
}

function cdp(wsUrl, commands, onEvent) {
  return new Promise((resolve) => {
    const ws = new WebSocket(wsUrl)
    let id = 0
    const send = (method, params) => ws.send(JSON.stringify({ id: ++id, method, params: params || {} }))
    ws.addEventListener('open', () => {
      commands.forEach((c) => send(c[0], c[1]))
      setTimeout(() => { try { ws.close() } catch {} resolve() }, 1500)
    })
    ws.addEventListener('message', (ev) => {
      if (!onEvent) return
      try { onEvent(JSON.parse(ev.data)) } catch {}
    })
    ws.addEventListener('error', () => resolve())
  })
}

async function main() {
  let version = null
  for (let i = 0; i < 30; i += 1) {
    try { version = await getJSON('/json/version'); break } catch {}
    await new Promise((r) => setTimeout(r, 500))
  }
  if (version) {
    // 授予麦克风权限，避免 headful Edge 弹窗挡住 getUserMedia
    await cdp(version.webSocketDebuggerUrl, [
      ['Browser.grantPermissions', { origin: ORIGIN, permissions: ['audioCapture'] }],
    ])
    console.log('GRANTED audioCapture for ' + ORIGIN)
  }

  let targets = []
  for (let i = 0; i < 30; i += 1) {
    try {
      targets = await getJSON('/json/list')
      if (targets.some((t) => t.type === 'page' && /4173/.test(t.url))) break
    } catch {}
    await new Promise((r) => setTimeout(r, 500))
  }
  const page = targets.find((t) => t.type === 'page' && /4173/.test(t.url))
  if (!page) {
    console.log('NO_PAGE_TARGET targets=' + JSON.stringify(targets.map((t) => t.url).slice(0, 8)))
    return
  }
  console.log('TARGET_URL=' + page.url)

  const ws = new WebSocket(page.webSocketDebuggerUrl)
  const lines = []
  let id = 0
  const send = (method, params) => ws.send(JSON.stringify({ id: ++id, method, params: params || {} }))

  ws.addEventListener('open', () => {
    send('Runtime.enable')
    send('Log.enable')
    send('Page.enable')
    setTimeout(() => send('Page.reload', { ignoreCache: true }), 600)
  })
  ws.addEventListener('message', (ev) => {
    let msg
    try { msg = JSON.parse(ev.data) } catch { return }
    if (msg.method === 'Runtime.consoleAPICalled') {
      const text = (msg.params.args || []).map((a) => a.value ?? a.description ?? '').join(' ')
      if (text.includes('[spike]')) {
        lines.push(text)
        console.log(text)
      }
    } else if (msg.method === 'Runtime.exceptionThrown') {
      const d = msg.params.exceptionDetails
      console.log('EXCEPTION ' + (d.exception?.description || d.text))
    }
  })

  await new Promise((r) => setTimeout(r, SECONDS * 1000))
  console.log('--- collected ' + lines.length + ' spike lines ---')
  ws.close()
}

main().catch((e) => { console.log('SCRIPT_ERROR ' + e.message); process.exit(1) })
