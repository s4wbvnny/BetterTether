import { app, BrowserWindow, ipcMain, Tray, Menu, nativeImage, dialog } from 'electron'
import { execFile, spawn } from 'child_process'
import { join, dirname, resolve } from 'path'
import { createWriteStream, readFileSync, writeFileSync, existsSync, chmodSync } from 'fs'
import { chmod, copyFile, mkdir, readdir, rm, truncate } from 'fs/promises'
import { promisify } from 'util'
import { IPC } from '../shared/channels'
import type { DaemonStatus, AppSettings, UpdateInfo, UpdateProgress } from '../shared/types'

const execFileAsync = promisify(execFile)
const LOG_PATH = '/var/log/bettertether.log'
const LOG_LINES = 500
let logPath = LOG_PATH

let mainWindow: BrowserWindow | null = null
let tray: Tray | null = null
let forceQuit = false
let systemQuit = false

const DAEMON_PORT = 9400
const POLL_INTERVAL = 1000
const PLIST_LABEL = 'com.s4wbvnny.bettertether'
const PLIST_PATH = '/Library/LaunchDaemons/com.s4wbvnny.bettertether.plist'
const DAEMON_PATH = '/usr/local/bin/bettertether'
const UNINSTALL_PATH = '/usr/local/bin/bettertether-uninstall'
const SETTINGS_PATH = join(app.getPath('userData'), 'settings.json')
const GITHUB_REPO = 's4wbvnny/BetterTether'


function getCurrentVersion(): string {
  try {
    return app.getVersion()
  } catch {
    return '0.0.0'
  }
}

function parseSemver(v: string): [number, number, number] {
  const match = v.replace(/^v/, '').match(/^(\d+)\.(\d+)\.(\d+)/)
  if (!match) return [0, 0, 0]
  return [parseInt(match[1], 10), parseInt(match[2], 10), parseInt(match[3], 10)]
}

function isNewerVersion(latest: string, current: string): boolean {
  const [lMaj, lMin, lPat] = parseSemver(latest)
  const [cMaj, cMin, cPat] = parseSemver(current)
  if (lMaj !== cMaj) return lMaj > cMaj
  if (lMin !== cMin) return lMin > cMin
  return lPat > cPat
}

let lastUpdateInfo: UpdateInfo | null = null
let activeDownload: { controller: AbortController; dest: string } | null = null

function updateArch(): 'arm64' | 'x64' {
  return process.arch === 'arm64' ? 'arm64' : 'x64'
}

function sendUpdateProgress(p: UpdateProgress) {
  if (mainWindow && !mainWindow.isDestroyed()) {
    mainWindow.webContents.send(IPC.ON_UPDATE_PROGRESS, p)
  }
}

async function checkForUpdates(): Promise<UpdateInfo> {
  try {
    const res = await fetch(`https://api.github.com/repos/${GITHUB_REPO}/releases/latest`, {
      headers: { 'Accept': 'application/vnd.github.v3+json' },
    })
    if (!res.ok) return { available: false, version: '', url: '', body: '', error: 'http', downloadUrl: '', downloadSize: 0 }

    const data = await res.json()
    const tag: string = data.tag_name ?? ''
    const body: string = data.body ?? ''
    const htmlUrl: string = data.html_url ?? ''

    if (!tag) return { available: false, version: '', url: '', body: '', error: 'none', downloadUrl: '', downloadSize: 0 }

    const arch = updateArch()
    const assets: Array<{ name?: string; size?: number; browser_download_url?: string }> = data.assets ?? []
    const asset = assets.find((a) => a.name?.endsWith(`-${arch}.dmg`))
    const downloadUrl = asset?.browser_download_url ?? ''
    const downloadSize = asset?.size ?? 0

    const current = getCurrentVersion()
    const available = isNewerVersion(tag, current)
    console.log(`[update] check complete: latest=${tag} current=${current} available=${available} asset=${asset?.name ?? 'none'}`)

    lastUpdateInfo = { available, version: tag, url: htmlUrl, body, error: 'none', downloadUrl, downloadSize }
    return lastUpdateInfo
  } catch (e) {
    console.error('[update] check failed:', e)
    return { available: false, version: '', url: '', body: '', error: 'network', downloadUrl: '', downloadSize: 0 }
  }
}

async function downloadUpdate(): Promise<void> {
  if (activeDownload) return
  if (!app.isPackaged) {
    sendUpdateProgress({ phase: 'error', percent: 0, message: 'Updates are only available in the packaged app.' })
    return
  }
  const info = lastUpdateInfo
  if (!info || !info.available || !info.downloadUrl) {
    sendUpdateProgress({ phase: 'error', percent: 0, message: 'No update download available.' })
    return
  }

  const controller = new AbortController()
  const dest = join(app.getPath('temp'), `BetterTether-${info.version}-${updateArch()}.dmg`)
  activeDownload = { controller, dest }

  try {
    const res = await fetch(info.downloadUrl, { signal: controller.signal, redirect: 'follow' })
    if (!res.ok || !res.body) throw new Error(`HTTP ${res.status}`)

    const total = info.downloadSize || Number(res.headers.get('content-length')) || 0
    const reader = res.body.getReader()
    const file = createWriteStream(dest)
    let received = 0
    let prevPercent = -1

    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      received += value.byteLength
      file.write(Buffer.from(value))
      const percent = total > 0 ? Math.min(99, Math.round((received / total) * 100)) : 0
      if (percent !== prevPercent) {
        prevPercent = percent
        sendUpdateProgress({ phase: 'download', percent, receivedBytes: received, totalBytes: total })
      }
    }
    await new Promise<void>((resolveWrite, rejectWrite) => {
      file.on('error', rejectWrite)
      file.end(() => resolveWrite())
    })
    activeDownload = null

    await stageUpdate(dest, info)
  } catch (e) {
    activeDownload = null
    await rm(dest, { force: true }).catch(() => {})
    if ((e as Error)?.name === 'AbortError') {
      sendUpdateProgress({ phase: 'error', percent: 0, message: 'Update cancelled.' })
    } else {
      console.error('[update] download failed:', e)
      sendUpdateProgress({ phase: 'error', percent: 0, message: 'Update download failed.' })
    }
  }
}

async function stageUpdate(dmgPath: string, info: UpdateInfo): Promise<void> {
  sendUpdateProgress({ phase: 'stage', percent: 5, message: 'Preparing update…' })
  const mountPoint = join(app.getPath('temp'), `bt-mount-${Date.now()}`)
  const stagedDir = join(app.getPath('userData'), 'update-stage')
  let appEntry = ''

  try {
    await mkdir(mountPoint, { recursive: true })
    await mkdir(stagedDir, { recursive: true })

    sendUpdateProgress({ phase: 'stage', percent: 15, message: 'Mounting installer image…' })
    // Every argument is passed as its own argv entry, never interpolated into a
    // shell string, so a release tag or a user name containing a quote cannot
    // become shell code. The privilege model is unchanged from before.
    await execFileAsync('sudo', ['xattr', '-dr', 'com.apple.quarantine', dmgPath], { timeout: 30_000 }).catch(() => {})
    await execFileAsync('sudo', ['/sbin/hdiutil', 'attach', dmgPath, '-nobrowse', '-readonly', '-mountpoint', mountPoint], {
      timeout: 60_000,
    })

    const entries = await readdir(mountPoint)
    appEntry = entries.find((e) => e.endsWith('.app')) ?? ''
    if (!appEntry) throw new Error('No app bundle found in installer image')

    const stagedApp = join(stagedDir, appEntry)
    sendUpdateProgress({ phase: 'stage', percent: 35, message: 'Copying app bundle…' })
    await rm(stagedApp, { recursive: true, force: true }).catch(() => {})
    await execFileAsync('sudo', ['/usr/bin/ditto', join(mountPoint, appEntry), stagedApp], { timeout: 120_000 })

    if (!existsSync(join(stagedApp, 'Contents', 'MacOS'))) {
      throw new Error('Staged app bundle is missing its executable')
    }
    sendUpdateProgress({ phase: 'stage', percent: 95, message: 'Finalizing…' })
  } catch (e) {
    console.error('[update] staging failed:', e)
    sendUpdateProgress({ phase: 'error', percent: 0, message: 'Update configuration failed.' })
    throw e
  } finally {
    await execFileAsync('sudo', ['/sbin/hdiutil', 'detach', mountPoint], { timeout: 30_000 }).catch(() => {})
    await rm(mountPoint, { recursive: true, force: true }).catch(() => {})
    await rm(dmgPath, { force: true }).catch(() => {})
  }
  console.log(`[update] staged ${appEntry} (${info.version})`)
  sendUpdateProgress({ phase: 'ready', percent: 100, message: 'Update ready. Restart BetterTether to apply.' })
}

async function restartForUpdate(): Promise<{ ok: boolean; error?: string }> {
  const stagedDir = join(app.getPath('userData'), 'update-stage')
  let appEntry = ''
  try {
    const entries = await readdir(stagedDir)
    appEntry = entries.find((e) => e.endsWith('.app')) ?? ''
  } catch {
    return { ok: false, error: 'No staged update found.' }
  }
  if (!appEntry) return { ok: false, error: 'No staged update found.' }

  const stagedApp = join(stagedDir, appEntry)
  const currentApp = resolve(dirname(process.execPath), '..', '..')

  if (!app.isPackaged) {
    return { ok: false, error: 'Updates are only available in the packaged app.' }
  }
  // Gatekeeper runs quarantined apps out of a throwaway translocated path. There
  // is nothing durable to replace there, so the update would silently not apply.
  if (currentApp.includes('/AppTransLocation/')) {
    return { ok: false, error: 'Move BetterTether to Applications before updating.' }
  }

  const installerSrc = resourcePath('update-install.sh')
  if (!existsSync(installerSrc)) {
    return { ok: false, error: 'The installer script is missing from the app bundle.' }
  }

  const scriptPath = join(app.getPath('temp'), `bt-update-install-${Date.now()}.sh`)
  await copyFile(installerSrc, scriptPath)
  await chmod(scriptPath, 0o755)

  // Authenticate before quitting. The installer runs detached and the app exits
  // immediately, so an authentication failure there would remove the window and
  // leave the update unapplied, with nothing on screen to explain it.
  try {
    await execFileAsync('sudo', ['-n', 'true'], { timeout: 5_000 })
  } catch {
    try {
      await execFileAsync('sudo', ['-v'], { timeout: 120_000 })
    } catch {
      await rm(scriptPath, { force: true }).catch(() => {})
      return { ok: false, error: 'Administrator authentication failed.' }
    }
  }

  try {
    // Arguments go in an argv array, never a shell string: a path or a release
    // tag containing a quote can no longer become shell code.
    const child = spawn('sudo', [scriptPath, currentApp, stagedApp, String(process.pid)], {
      detached: true,
      stdio: 'ignore',
    })
    child.unref()
  } catch (e) {
    console.error('[update] failed to start installer:', e)
    await rm(scriptPath, { force: true }).catch(() => {})
    return { ok: false, error: 'Could not start the updater.' }
  }

  forceQuit = true
  setTimeout(() => app.quit(), 300)
  return { ok: true }
}

function cancelUpdate(): void {
  if (activeDownload) {
    activeDownload.controller.abort()
    activeDownload = null
  }
}

function loadSettings(): AppSettings {
  try {
    if (existsSync(SETTINGS_PATH)) {
      return JSON.parse(readFileSync(SETTINGS_PATH, 'utf-8'))
    }
  } catch { /* ignore */ }
  return { quitFromDockQuitsApp: false }
}

function saveSettings(s: AppSettings) {
  try {
    writeFileSync(SETTINGS_PATH, JSON.stringify(s, null, 2), 'utf-8')
  } catch { /* ignore */ }
}

let pollTimer: ReturnType<typeof setInterval> | null = null
let logPollTimer: ReturnType<typeof setInterval> | null = null

function resourcePath(name: string): string {
  return app.isPackaged
    ? join(process.resourcesPath, name)
    : join(__dirname, '../../resources', name)
}

async function installAndBootstrapDaemon(): Promise<void> {
  const binaryRes = resourcePath('bettertether')
  const uninstallRes = resourcePath('bettertether-uninstall')
  const plistRes = resourcePath('com.s4wbvnny.bettertether.plist')
  const configRes = resourcePath('default.toml')

  if (!existsSync(binaryRes)) {
    console.error('[install] bundled binary not found at', binaryRes)
    return
  }
  if (!existsSync(plistRes)) {
    console.error('[install] bundled plist not found at', plistRes)
    return
  }

  let cpConfig = ''
  if (existsSync(configRes)) {
    cpConfig = `mkdir -p /etc/bettertether && ([ -f /etc/bettertether/bettertether.toml ] || cp -f '${configRes}' /etc/bettertether/bettertether.toml) &&`
  }

  let cpUninstall = ''
  if (existsSync(uninstallRes)) {
    cpUninstall = `cp -f '${uninstallRes}' ${UNINSTALL_PATH} && chmod +x ${UNINSTALL_PATH} &&`
  }

  const script = `${cpConfig}
${cpUninstall}
mkdir -p /usr/local/bin
cp -f '${binaryRes}' ${DAEMON_PATH}
chmod +x ${DAEMON_PATH}
xattr -dr com.apple.quarantine ${DAEMON_PATH} 2>/dev/null || true
xattr -dr com.apple.quarantine ${UNINSTALL_PATH} 2>/dev/null || true
cp -f '${plistRes}' ${PLIST_PATH}
xattr -dr com.apple.quarantine ${PLIST_PATH} 2>/dev/null || true
chmod 644 ${PLIST_PATH}
chown root:wheel ${PLIST_PATH}
/bin/launchctl bootout system/${PLIST_LABEL} 2>/dev/null || true
/bin/launchctl bootstrap system '${PLIST_PATH}'
/bin/launchctl kickstart -k system/${PLIST_LABEL}`

  try {
    await execFileAsync('sudo', ['/bin/sh', '-c', script], { timeout: 30_000 })
    console.log('[install] daemon installed and bootstrapped')
  } catch (e) {
    console.error('[install] installation/bootstrap failed:', e)
    throw e
  }
}

async function isDaemonRunning(): Promise<boolean> {
  try {
    const { stdout } = await execFileAsync('launchctl', ['print', `system/${PLIST_LABEL}`])
    return stdout.includes('state = running')
  } catch {
    return false
  }
}

async function toggleDaemon(start: boolean, window: BrowserWindow | null) {
  if (start) {
    try {
      await installAndBootstrapDaemon()
    } catch (e) {
      console.error('[daemon] start failed:', e)
    }
  } else {
    const stopCmd = `/bin/launchctl bootout system ${PLIST_PATH}`
    try {
      await execFileAsync('sudo', ['/bin/sh', '-c', stopCmd], { timeout: 30_000 })
    } catch (e) {
      console.error('[daemon] stop failed:', e)
    }
  }
  await new Promise(r => setTimeout(r, 1500))
  const status = await fetchStatus()
  if (window && !window.isDestroyed()) window.webContents.send(IPC.POLL_STATUS, status)
}

let prevSentBytes = 0
let prevRecvBytes = 0
let prevTimestamp = Date.now()
let cumulativeSentBytes = 0
let cumulativeRecvBytes = 0

async function fetchStatus(): Promise<DaemonStatus> {
  const running = await isDaemonRunning()
  if (!running) {
    prevSentBytes = 0
    prevRecvBytes = 0
    cumulativeSentBytes = 0
    cumulativeRecvBytes = 0
    return { running: false, active: false, relay: null, uptime: '', hotspot: { enabled: false } }
  }

  try {
    const res = await fetch(`http://127.0.0.1:${DAEMON_PORT}/api/status`)
    if (!res.ok) return { running: true, active: false, relay: null, uptime: '', hotspot: { enabled: false } }

    const data = await res.json()
    if (typeof data.logPath === 'string') logPath = data.logPath

    const now = Date.now()
    const elapsed = (now - prevTimestamp) / 1000

    let sentRate = 0
    let recvRate = 0

    const relayData = data.relay
    if (elapsed > 0 && relayData) {
      const sb = relayData.sentBytes ?? relayData.sent_bytes ?? 0
      const rb = relayData.recvBytes ?? relayData.recv_bytes ?? 0
      sentRate = prevSentBytes > 0 ? Math.max(0, (sb - prevSentBytes) / elapsed) : 0
      recvRate = prevRecvBytes > 0 ? Math.max(0, (rb - prevRecvBytes) / elapsed) : 0
      prevSentBytes = sb
      prevRecvBytes = rb
      cumulativeSentBytes = Math.max(cumulativeSentBytes, sb)
      cumulativeRecvBytes = Math.max(cumulativeRecvBytes, rb)
    } else {
      prevSentBytes = 0
      prevRecvBytes = 0
    }
    prevTimestamp = now

    const relay = relayData
      ? {
          connected: relayData.connected ?? relayData.connected ?? false,
          sentBytes: relayData.sentBytes ?? relayData.sent_bytes ?? 0,
          recvBytes: relayData.recvBytes ?? relayData.recv_bytes ?? 0,
          sentRate,
          recvRate,
          phoneMAC: relayData.phoneMAC ?? relayData.phone_mac ?? '',
          clientIP: relayData.clientIP ?? relayData.client_ip ?? '',
          connectedAt: relayData.connectedAt ?? relayData.connected_at ?? '',
        }
      : null

    let out: DaemonStatus = {
      running: data.running ?? false,
      active: data.active ?? false,
      relay,
      uptime: data.uptime ?? '',
      hotspot: data.hotspot ?? { enabled: false },
      logPath: typeof data.logPath === 'string' ? data.logPath : '',
    }

    // Fallback: if no API relay data but daemon is running, try log file for traffic stats
    if (!out.relay && out.running) {
      const logStats = await parseLogTraffic()
      if (logStats) {
        cumulativeSentBytes = Math.max(cumulativeSentBytes, logStats.sentBytes)
        cumulativeRecvBytes = Math.max(cumulativeRecvBytes, logStats.recvBytes)
        out = {
          ...out,
          relay: {
            connected: false,
            sentBytes: cumulativeSentBytes,
            recvBytes: cumulativeRecvBytes,
            sentRate: 0,
            recvRate: 0,
            phoneMAC: '',
            clientIP: '',
            connectedAt: '',
          },
        }
      } else if (cumulativeSentBytes > 0 || cumulativeRecvBytes > 0) {
        out = {
          ...out,
          relay: {
            connected: false,
            sentBytes: cumulativeSentBytes,
            recvBytes: cumulativeRecvBytes,
            sentRate: 0,
            recvRate: 0,
            phoneMAC: '',
            clientIP: '',
            connectedAt: '',
          },
        }
      }
    }

    return out
  } catch (e) {
    console.error('[fetchStatus] error:', e)
    // API unreachable — try log file fallback
    const logStats = await parseLogTraffic()
    if (logStats) {
      cumulativeSentBytes = Math.max(cumulativeSentBytes, logStats.sentBytes)
      cumulativeRecvBytes = Math.max(cumulativeRecvBytes, logStats.recvBytes)
      return {
        running: true,
        active: false,
        relay: {
          connected: false,
          sentBytes: cumulativeSentBytes,
          recvBytes: cumulativeRecvBytes,
          sentRate: 0,
          recvRate: 0,
          phoneMAC: '',
          clientIP: '',
          connectedAt: '',
        },
        uptime: '',
        hotspot: { enabled: false },
      }
    }
    if (cumulativeSentBytes > 0 || cumulativeRecvBytes > 0) {
      return {
        running: true,
        active: false,
        relay: {
          connected: false,
          sentBytes: cumulativeSentBytes,
          recvBytes: cumulativeRecvBytes,
          sentRate: 0,
          recvRate: 0,
          phoneMAC: '',
          clientIP: '',
          connectedAt: '',
        },
        uptime: '',
        hotspot: { enabled: false },
      }
    }
    return { running: true, active: false, relay: null, uptime: '', hotspot: { enabled: false } }
  }
}

async function setHotspot(enabled: boolean): Promise<{ ok: boolean; error?: string }> {
  try {
    const res = await fetch(`http://127.0.0.1:${DAEMON_PORT}/api/hotspot/${enabled ? 'start' : 'stop'}`, { method: 'POST' })
    let data: { error?: string } = {}
    try {
      data = await res.json()
    } catch { /* non-JSON response */ }
    if (!res.ok) return { ok: false, error: data.error ?? `HTTP ${res.status}` }
    return { ok: true }
  } catch (e) {
    return { ok: false, error: e instanceof Error ? e.message : String(e) }
  }
}

async function parseLogTraffic(): Promise<{ sentBytes: number; recvBytes: number } | null> {
  if (!logPath) return null
  try {
    const { stdout } = await execFileAsync('tail', ['-n', '500', logPath])
    const lines = stdout.split('\n').reverse()
    for (const line of lines) {
      if (!line.includes('Traffic Monitor')) continue
      const clean = line.replace(/\x1b\[\d+(?:;\d+)*m/g, '')
      const sentMatch = clean.match(/sent[=:]["']?\s*([\d.]+)\s*KB/i)
      const recvMatch = clean.match(/received[=:]["']?\s*([\d.]+)\s*KB/i)
      if (sentMatch && recvMatch) {
        return {
          sentBytes: Math.round(parseFloat(sentMatch[1]) * 1024),
          recvBytes: Math.round(parseFloat(recvMatch[1]) * 1024),
        }
      }
    }
  } catch { /* ignore */ }
  return null
}

async function fetchLogs(): Promise<string> {
  if (!logPath) return ''
  try {
    const { stdout } = await execFileAsync('tail', ['-n', String(LOG_LINES), logPath])
    return stdout
  } catch {
    return ''
  }
}

async function clearLogs(): Promise<void> {
  try {
    const res = await fetch(`http://127.0.0.1:${DAEMON_PORT}/api/logs/clear`, { method: 'POST' })
    if (res.ok) return
  } catch { /* daemon API unavailable; fall back to local truncate */ }
  if (!logPath) return
  try {
    let lastLine = ''
    try {
      const { stdout } = await execFileAsync('tail', ['-n', '1', logPath])
      lastLine = stdout.trimEnd()
    } catch { /* no file yet */ }
    await truncate(logPath, 0)
    if (lastLine) {
      writeFileSync(logPath, lastLine + '\n')
    }
  } catch {
    // ignore
  }
}

async function uninstallEverything(): Promise<void> {
  const script = `launchctl bootout system ${PLIST_PATH} 2>/dev/null || true
sleep 1
rm -f ${PLIST_PATH}
rm -f ${DAEMON_PATH}
rm -f ${UNINSTALL_PATH}
rm -f ${LOG_PATH}
rm -rf /etc/bettertether
rm -rf ~/Library/Preferences/com.s4wbvnny.bettertether-ui.plist
rm -rf ~/Library/Caches/com.s4wbvnny.bettertether-ui
rm -rf ~/Library/Application\\ Support/com.s4wbvnny.bettertether-ui`
  try {
    await execFileAsync('sudo', ['/bin/sh', '-c', script], { timeout: 30_000 })
  } catch (e) {
    console.error('[uninstall] failed:', e)
  }
}

function startPolling() {
  stopPolling()
  pollTimer = setInterval(async () => {
    const status = await fetchStatus()
    if (mainWindow && !mainWindow.isDestroyed()) {
      mainWindow.webContents.send(IPC.POLL_STATUS, status)
    }
    if (tray) {
      const connected = status.active
      tray.setToolTip(connected ? 'BetterTether — Connected' : status.running ? 'BetterTether — Running' : 'BetterTether — Stopped')
    }
  }, POLL_INTERVAL)

  logPollTimer = setInterval(async () => {
    if (!mainWindow || mainWindow.isDestroyed() || !mainWindow.isVisible()) return
    const logs = await fetchLogs()
    if (mainWindow && !mainWindow.isDestroyed()) {
      mainWindow.webContents.send(IPC.POLL_LOGS, logs)
    }
  }, 2000)
}

function stopPolling() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  if (logPollTimer) {
    clearInterval(logPollTimer)
    logPollTimer = null
  }
}

function buildTrayContextMenu() {
  return Menu.buildFromTemplate([
    { label: 'Show Window', click: () => {
      app.dock?.show()
      if (mainWindow && !mainWindow.isDestroyed()) {
        mainWindow.show()
        mainWindow.focus()
      } else {
        createWindow()
      }
    }},
    { type: 'separator' },
    { label: 'Quit', click: async () => {
      forceQuit = true
      await toggleDaemon(false, null)
      app.quit()
    }},
  ])
}

function createTrayIcon(): Electron.NativeImage {
  const iconPath = app.isPackaged
    ? join(process.resourcesPath, 'tray-icon.png')
    : join(__dirname, '../../resources/tray-icon.png')
  const icon = nativeImage.createFromPath(iconPath)
  return icon.resize({ width: 22, height: 22 })
}

function createTray() {
  tray = new Tray(createTrayIcon())
  tray.setToolTip('BetterTether')
  tray.setContextMenu(buildTrayContextMenu())
}

function createWindow() {
  mainWindow = new BrowserWindow({
    width: 440,
    height: 640,
    resizable: false,
    titleBarStyle: 'hiddenInset',
    trafficLightPosition: { x: 12, y: 12 },
    backgroundColor: '#18181b',
    webPreferences: {
      preload: join(__dirname, '../preload/index.js'),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: false,
    },
  })

  if (app.isPackaged) {
    mainWindow.loadFile(join(__dirname, '../renderer/index.html'))
  } else {
    mainWindow.loadURL('http://localhost:5173')
  }

  mainWindow.on('close', (e) => {
    e.preventDefault()
    if (forceQuit) {
      mainWindow?.destroy()
      return
    }
    if (systemQuit) {
      const settings = loadSettings()
      if (settings.quitFromDockQuitsApp) {
        mainWindow?.destroy()
        return
      }
    }
    mainWindow?.hide()
    app.dock?.hide()
  })
}

// IPC handlers
ipcMain.handle(IPC.GET_STATUS, async () => fetchStatus())
ipcMain.handle(IPC.START_DAEMON, async () => toggleDaemon(true, mainWindow))
ipcMain.handle(IPC.STOP_DAEMON, async () => toggleDaemon(false, mainWindow))
ipcMain.handle(IPC.SET_HOTSPOT, async (_e, enabled: boolean) => setHotspot(enabled))
ipcMain.handle(IPC.GET_LOGS, async () => fetchLogs())
ipcMain.handle(IPC.CLEAR_LOGS, async () => clearLogs())
ipcMain.handle(IPC.HIDE_WINDOW, () => { mainWindow?.hide() })
ipcMain.handle(IPC.UNINSTALL, async () => {
  forceQuit = true
  stopPolling()
  await uninstallEverything()
  app.quit()
})
ipcMain.handle(IPC.GET_SETTINGS, () => loadSettings())
ipcMain.handle(IPC.SET_SETTINGS, (_e, s: AppSettings) => saveSettings(s))
ipcMain.handle(IPC.CHECK_FOR_UPDATES, async () => {
  return checkForUpdates()
})
ipcMain.handle(IPC.DOWNLOAD_UPDATE, async () => {
  await downloadUpdate()
})
ipcMain.handle(IPC.CANCEL_UPDATE, () => {
  cancelUpdate()
})
ipcMain.handle(IPC.RESTART_FOR_UPDATE, async () => {
  return restartForUpdate()
})

app.on('before-quit', () => {
  systemQuit = !forceQuit
  // Stop daemon if still running on system quit (logout/shutdown)
  if (!forceQuit) {
    toggleDaemon(false, null)
  }
})

async function promptTouchIdSetup(): Promise<void> {
  if (process.platform !== 'darwin') return
  try {
    const pamFile = '/etc/pam.d/sudo_local'
    const pamTidLine = 'auth       sufficient     pam_tid.so'
    try {
      const { stdout } = await execFileAsync('grep', ['-E', '^auth\\s+sufficient\\s+pam_tid\\.so', pamFile])
      if (stdout.trim()) return // already enabled
    } catch { /* line not found or file missing */ }

    const hasTouchId = await execFileAsync('uname', ['-m'])
      .then(({ stdout }) => stdout.trim() === 'arm64')
      .catch(() => false)
    if (!hasTouchId) return
    // Verify pam_tid.so module exists
    if (!existsSync('/usr/lib/pam/pam_tid.so')) return

    const { response } = await dialog.showMessageBox({
      type: 'info',
      title: 'Enable Touch ID for BetterTether',
      message: 'Touch ID detected',
      detail: 'BetterTether can use Touch ID for faster authentication instead of typing your password.\n\nThis requires enabling Touch ID for sudo. Would you like to enable it now?',
      buttons: ['Enable Touch ID', 'Skip'],
      defaultId: 0,
      cancelId: 1,
    })
    if (response !== 0) return

    // macOS 25 and earlier: osascript admin elevation works for /etc/pam.d/
    // macOS 26+: TCC changes may block osascript, fall back to clipboard
    let enabled = false
    try {
      const script = `if [ ! -f "${pamFile}" ]; then
        echo "# sudo_local: local config file which survives system update and is included for sudo" > "${pamFile}"
        echo "# Enable Touch ID for sudo authentication" >> "${pamFile}"
        echo "${pamTidLine}" >> "${pamFile}"
      elif grep -q '^#.*auth.*sufficient.*pam_tid\\.so' "${pamFile}"; then
        sed -i '' 's/^#.*auth.*sufficient.*pam_tid\\.so.*/'"${pamTidLine}"'/' "${pamFile}"
      fi`
      await execFileAsync('osascript', ['-e', `do shell script "${script.replace(/"/g, '\\"')}" with administrator privileges`], { timeout: 30_000 })
      enabled = true
    } catch { /* macOS 26+ TCC blocks osascript for /etc/pam.d */ }

    if (enabled) {
      dialog.showMessageBox({ type: 'info', title: 'Touch ID Enabled', message: 'Touch ID for sudo has been enabled. You can now use Touch ID when BetterTether requests authentication.' })
    } else {
      // Fall back: copy command to clipboard and show instructions
      const cmd = `sudo bash -c 'if [ ! -f /etc/pam.d/sudo_local ]; then echo "# sudo_local: local config file which survives system update and is included for sudo" > /etc/pam.d/sudo_local; echo "# Enable Touch ID for sudo authentication" >> /etc/pam.d/sudo_local; echo "${pamTidLine}" >> /etc/pam.d/sudo_local; elif grep -q "^#.*auth.*sufficient.*pam_tid\\.so" /etc/pam.d/sudo_local; then sed -i "" "s/^#.*auth.*sufficient.*pam_tid\\.so.*/${pamTidLine}/" /etc/pam.d/sudo_local; fi'`
      await new Promise<void>((resolve, reject) => {
        const child = spawn('pbcopy', [], { stdio: ['pipe', 'ignore', 'ignore'] })
        child.stdin.write(cmd)
        child.stdin.end()
        child.on('close', (code) => code === 0 ? resolve() : reject(new Error(`pbcopy exited ${code}`)))
        child.on('error', reject)
      })
      dialog.showMessageBox({
        type: 'info',
        title: 'Enable Touch ID Manually',
        message: 'A command has been copied to your clipboard.',
        detail: 'Open Terminal, paste the command, and press Enter to enable Touch ID for sudo. Then restart BetterTether.',
        buttons: ['OK'],
      })
    }
  } catch (e) {
    console.error('[touchid] setup failed:', e)
  }
}

app.whenReady().then(() => {
  if (process.platform === 'darwin' && app.dock) {
    app.dock.show()
  }

  const appMenu = Menu.buildFromTemplate([
    { role: 'appMenu' },
    {
      label: 'File',
      submenu: [
        {
          label: 'Quit',
          accelerator: 'CmdOrCtrl+Q',
          click: async () => {
            forceQuit = true
            await toggleDaemon(false, null)
            app.quit()
          },
        },
      ],
    },
    {
      label: 'Edit',
      submenu: [
        { role: 'undo' },
        { role: 'redo' },
        { type: 'separator' },
        { role: 'cut' },
        { role: 'copy' },
        { role: 'paste' },
        { role: 'selectAll' },
      ],
    },
  ])
  Menu.setApplicationMenu(appMenu)

  createTray()
  createWindow()
  startPolling()
  promptTouchIdSetup()
})

app.on('activate', () => {
  app.dock?.show()
  if (mainWindow && !mainWindow.isDestroyed()) {
    mainWindow.show()
    mainWindow.focus()
  } else if (BrowserWindow.getAllWindows().length === 0) {
    createWindow()
  }
})

app.on('window-all-closed', () => {
  app.quit()
})

app.on('will-quit', () => {
  stopPolling()
})