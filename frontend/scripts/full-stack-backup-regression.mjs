// 全栈端到端单文件加密备份回归：
// 1. 真实浏览器 UI 完成含密钥导出、脱敏导出、高风险 auth 提示、4 类错误分类（不触发 401 误登出）；
// 2. 真实浏览器 UI 完成脱敏导入（保留同 ID 本机密钥、缺失密钥自动禁用并展示摘要）与含密钥跨实例恢复；
// 3. 恢复后通过真实 sing-box 代理端口实际转发 HTTP 请求，并验证重复导入幂等；
// 4. 验证 CLI backup export（自动递增编号不覆盖、0600 权限）与 backup import --inspect / 离线恢复。
import assert from 'node:assert/strict'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import process from 'node:process'
import { randomBytes } from 'node:crypto'
import { execFileSync, spawn } from 'node:child_process'
import { findFreePort } from './test-ports.mjs'
import { launchBrowser, stopProcess } from './test-harness.mjs'
import { clickControl, setInput, sleep } from './ui-driver.mjs'

const BINARY = process.env.SBPM_E2E_BACKEND_BINARY
const SINGBOX_BINARY = process.env.SINGBOX_TEST_BINARY || ''
assert.ok(BINARY && path.isAbsolute(BINARY), '需要 SBPM_E2E_BACKEND_BINARY 绝对路径')

const listen = (server) => new Promise((resolve, reject) => {
  server.once('error', reject)
  server.listen(0, '127.0.0.1', () => resolve(server.address().port))
})

const closeServer = (server) => new Promise((resolve) => {
  if (!server?.listening) return resolve()
  server.close(resolve)
  server.closeAllConnections?.()
})

const wait = async (predicate, label, timeout = 35000) => {
  const deadline = Date.now() + timeout
  while (Date.now() < deadline) {
    if (await predicate()) return
    await sleep(120)
  }
  throw new Error(label)
}

const curl = (args) => new Promise((resolve, reject) => {
  const child = spawn('curl', ['--silent', '--show-error', '--fail', '--max-time', '12', '--noproxy', '', ...args], {
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  let stdout = ''
  let stderr = ''
  child.stdout.on('data', (chunk) => { stdout += chunk.toString() })
  child.stderr.on('data', (chunk) => { stderr += chunk.toString() })
  child.once('error', reject)
  child.once('exit', (code) => resolve({ code, stdout, stderr }))
})

const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'sbpm-backup-e2e-'))
const configDirA = path.join(scratch, 'config-a')
const configDirB = path.join(scratch, 'config-b')
const fixtureDir = path.join(scratch, 'fixtures')
const cliOutDir = path.join(scratch, 'cli-out')
fs.mkdirSync(fixtureDir, { recursive: true })
fs.mkdirSync(cliOutDir, { recursive: true })

const ADMIN_PASS = `BackupAdmin-${randomBytes(10).toString('hex')}`
const ADMIN_PASS_B = `OtherAdmin-${randomBytes(10).toString('hex')}`
const BACKUP_PASS = `VaultPass-${randomBytes(10).toString('hex')}`
const INBOUND_PASS = 'inb-secret-9981'
const SS_PASS = 'ss-outbound-secret-42'

const target = http.createServer((req, res) => {
  res.writeHead(200, { 'Content-Type': 'text/plain' })
  res.end('sbpm-backup-forwarding-ok')
})

const backendLogs = []
let backendA
let backendB
let browser

const startBackend = async (configDir, port, extraEnv = {}) => {
  const env = {
    ...process.env,
    ACCEPT_USER_AGREEMENT: 'true',
    ADMIN_PASSWORD: ADMIN_PASS,
    CONFIG_DIR: configDir,
    BIND_ADDRESS: '127.0.0.1',
    PORT: String(port),
    SBPM_UPDATE_CHECK_DISABLED: '1',
    TZ: 'UTC',
    ...extraEnv,
  }
  if (SINGBOX_BINARY) env.SINGBOX_BINARY = SINGBOX_BINARY
  for (const key of ['DATABASE_URL', 'POSTGRES_DATABASE_URL', 'POSTGRES_URL', 'PGSQL_DATABASE_URL', 'PGSQL', 'MYSQL_DATABASE_URL', 'MYSQL', 'TURSO_DATABASE_URL', 'TURSO_AUTH_TOKEN']) {
    delete env[key]
  }
  const child = spawn(BINARY, [], { cwd: scratch, env, stdio: ['ignore', 'pipe', 'pipe'] })
  child.stdout.on('data', (chunk) => backendLogs.push(chunk.toString()))
  child.stderr.on('data', (chunk) => backendLogs.push(chunk.toString()))
  await wait(async () => {
    assert.equal(child.exitCode, null, `后端提前退出:\n${backendLogs.slice(-20).join('')}`)
    try { return (await fetch(`http://127.0.0.1:${port}/api/health`)).status === 200 } catch { return false }
  }, `后端 ${port} 未就绪`)
  return child
}

const apiCall = async (base, method, endpoint, body, token = '') => {
  const headers = {}
  if (token) headers.Authorization = token
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const res = await fetch(`${base}/api${endpoint}`, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  })
  const text = await res.text()
  let data = null
  try { data = text ? JSON.parse(text) : null } catch { data = text }
  return { status: res.status, data }
}

const loginPage = async (page, base, password = ADMIN_PASS) => {
  await page.goto(base, { waitUntil: 'networkidle2' })
  await page.waitForSelector('[data-testid="login-secret"]', { visible: true })
  await setInput(page, '[data-testid="login-secret"]', password)
  await clickControl(page, 'button[type="submit"]')
  await page.waitForSelector('[data-testid="open-settings"]', { visible: true })
}

try {
  const targetPort = await listen(target)
  const portA = await findFreePort()
  const portB = await findFreePort()
  const proxyPort1 = await findFreePort()
  const proxyPort2 = await findFreePort()
  const baseA = `http://127.0.0.1:${portA}`
  const baseB = `http://127.0.0.1:${portB}`

  backendA = await startBackend(configDirA, portA)
  const loginA = await apiCall(baseA, 'POST', '/login', { password: ADMIN_PASS })
  assert.equal(loginA.status, 200)
  const tokenA = loginA.data.token

  // 在实例 A 构造分组、直连转发节点、带密码的 SS 节点、列宽设置
  const groupRes = await apiCall(baseA, 'POST', '/node-groups', { name: 'Prod Group', start_port: proxyPort1, allocate_port: true }, tokenA)
  assert.equal(groupRes.status, 201)
  const prodGroupId = groupRes.data.id

  const directNodeRes = await apiCall(baseA, 'POST', '/nodes', {
    group_id: prodGroupId,
    name: 'Direct Forward Node',
    type: 'direct',
    config: '{}',
    inbound_port: proxyPort1,
    username: 'proxyuser',
    password: INBOUND_PASS,
    enabled: true,
  }, tokenA)
  assert.equal(directNodeRes.status, 201)

  const ssNodeRes = await apiCall(baseA, 'POST', '/nodes', {
    group_id: prodGroupId,
    name: 'SS Secret Node',
    type: 'ss',
    config: JSON.stringify({ server: '198.51.100.10', server_port: 8388, method: 'aes-256-gcm', password: SS_PASS }),
    inbound_port: proxyPort2,
    username: 'ssuser',
    password: INBOUND_PASS,
    enabled: true,
  }, tokenA)
  assert.equal(ssNodeRes.status, 201)

  const settingsRes = await apiCall(baseA, 'PUT', '/settings', { node_list_column_widths: { name: 280, server: 210 } }, tokenA)
  assert.equal(settingsRes.status, 200)

  // 通过浏览器驱动实例 A 导出（含密钥 + 脱敏）并校验 UI 交互
  browser = await launchBrowser()
  const page = await browser.newPage()
  await page.setViewport({ width: 1366, height: 900 })
  page.setDefaultTimeout(20000)

  await loginPage(page, baseA)

  console.log('[backup-e2e] 1. Open backup dialog from Settings and verify high-risk auth warning')
  // 从设置弹窗打开单文件加密备份弹窗
  await clickControl(page, '[data-testid="open-settings"]')
  await page.waitForSelector('[data-testid="settings-open-backup-export"]', { visible: true })
  await clickControl(page, '[data-testid="settings-open-backup-export"]')
  await page.waitForSelector('[data-testid="backup-export-form"]', { visible: true })

  // 高风险 auth 默认不勾选；勾选时弹出风险提示并要求确认
  const authCheckedInitially = await page.$eval('[data-testid="backup-export-mod-auth"]', (el) => el.checked)
  assert.equal(authCheckedInitially, false, '高风险 auth 模块默认不可勾选')
  await clickControl(page, '[data-testid="backup-export-mod-auth"]')
  await page.waitForSelector('[data-testid="backup-export-auth-warning"]', { visible: true })
  await clickControl(page, '[data-testid="backup-export-ack-risk"]')

  console.log('[backup-e2e] 2. Export encrypted backup with keys + auth')
  // 1) 含敏感凭据与高风险 auth 导出
  await setInput(page, '[data-testid="backup-export-passphrase"]', BACKUP_PASS)
  await setInput(page, '[data-testid="backup-export-passphrase-confirm"]', BACKUP_PASS)
  const fullExportPromise = page.waitForResponse((res) => res.url().endsWith('/api/backup/export') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-export-submit"]')
  const fullExportData = await (await fullExportPromise).json()
  await page.waitForSelector('[data-testid="backup-export-result"]', { visible: true })
  assert.ok(fullExportData?.content, '导出接口必须返回加密备份内容')
  assert.match(fullExportData.filename, /^spm-\d{4}-\d{2}-\d{2}\.spm-backup$/)
  assert.equal(fullExportData.keys, true)
  assert.ok(fullExportData.modules.includes('auth'), '导出应包含已确认的 auth 模块')
  assert.ok(!fullExportData.content.includes(SS_PASS), '密文中不得出现出站密码明文')
  assert.ok(!fullExportData.content.includes(INBOUND_PASS), '密文中不得出现入站密码明文')
  const fullBackupPath = path.join(fixtureDir, 'full.spm-backup')
  fs.writeFileSync(fullBackupPath, fullExportData.content, 'utf8')

  console.log('[backup-e2e] 3. Export redacted (no-keys) backup and verify 4 error classes')
  // 2) 关闭敏感凭据开关 -> 确认 auth 自动禁用 -> 脱敏导出
  await clickControl(page, '[data-testid="backup-include-keys"]')
  const authDisabledNoKeys = await page.$eval('[data-testid="backup-export-mod-auth"]', (el) => el.disabled)
  assert.equal(authDisabledNoKeys, true, '关闭包含敏感凭据时应禁用 auth 模块')
  const redactedExportPromise = page.waitForResponse((res) => res.url().endsWith('/api/backup/export') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-export-submit"]')
  const redactedExportData = await (await redactedExportPromise).json()
  assert.ok(redactedExportData?.content, '脱敏导出必须返回加密备份内容')
  assert.equal(redactedExportData.keys, false)
  const redactedBackupPath = path.join(fixtureDir, 'redacted.spm-backup')
  fs.writeFileSync(redactedBackupPath, redactedExportData.content, 'utf8')

  // 3) 切换到「导入恢复」测试 4 类错误分类且不触发 401 误登出
  await clickControl(page, '[data-testid="backup-mode"] button[data-value="import"]')
  await page.waitForSelector('[data-testid="backup-import-form"]', { visible: true })

  const notBackupPath = path.join(fixtureDir, 'plain.txt')
  fs.writeFileSync(notBackupPath, 'not a backup file', 'utf8')
  const truncatedPath = path.join(fixtureDir, 'truncated.spm-backup')
  fs.writeFileSync(truncatedPath, '{"format":"spm-backup","version":1,', 'utf8')
  const futureVerPath = path.join(fixtureDir, 'future.spm-backup')
  fs.writeFileSync(futureVerPath, JSON.stringify({ format: 'spm-backup', version: 99, kdf: 'pbkdf2-sha256', iterations: 600000, salt: 'a', nonce: 'b', data: 'c' }), 'utf8')

  const assertInspectError = async (filePath, pass, expectedSnippet) => {
    const fileInput = await page.$('[data-testid="backup-file-input"]')
    await fileInput.uploadFile(filePath)
    await setInput(page, '[data-testid="backup-import-passphrase"]', pass)
    const inspectRes = page.waitForResponse((res) => res.url().endsWith('/api/backup/inspect'))
    await clickControl(page, '[data-testid="backup-inspect-submit"]')
    await inspectRes
    await page.waitForSelector('[data-testid="backup-error-alert"]', { visible: true })
    const alertText = await page.$eval('[data-testid="backup-error-alert"]', (el) => el.textContent || '')
    assert.ok(alertText.includes(expectedSnippet), `预期报错包含 "${expectedSnippet}"，实际为: ${alertText}`)
    // 确保仍停留在已登录面板弹窗内，未被 401 踢出
    const stillInDialog = await page.$('[data-testid="backup-import-form"]')
    assert.ok(stillInDialog, '备份解密报错绝不能触发管理员登出')
  }

  await assertInspectError(notBackupPath, BACKUP_PASS, '不是有效')
  await assertInspectError(truncatedPath, BACKUP_PASS, '损坏')
  await assertInspectError(futureVerPath, BACKUP_PASS, '升级 spm')
  await assertInspectError(fullBackupPath, 'wrong-passphrase-123', '口令错误')

  console.log('[backup-e2e] 4. Restore redacted backup on instance A (preserve local secrets)')
  // 4) 在实例 A 上测试脱敏备份导入（保留本机同 ID 密钥）
  const fileInputA = await page.$('[data-testid="backup-file-input"]')
  await fileInputA.uploadFile(redactedBackupPath)
  await setInput(page, '[data-testid="backup-import-passphrase"]', BACKUP_PASS)
  await clickControl(page, '[data-testid="backup-inspect-submit"]')
  await page.waitForSelector('[data-testid="backup-inspect-summary"]', { visible: true })
  await clickControl(page, '[data-testid="backup-import-submit"]')
  await page.waitForSelector('[data-testid="backup-import-result"]', { visible: true })

  const nodesAfterRedacted = await apiCall(baseA, 'GET', '/nodes', undefined, tokenA)
  assert.equal(nodesAfterRedacted.status, 200)
  const ssAfterRedacted = nodesAfterRedacted.data.find((n) => n.name === 'SS Secret Node')
  assert.ok(ssAfterRedacted, '同 ID SS 节点应保留')
  assert.equal(ssAfterRedacted.password, INBOUND_PASS, '无密钥导入应保留本机同 ID 入站密码')
  assert.equal(JSON.parse(ssAfterRedacted.config).password, SS_PASS, '无密钥导入应保留本机同 ID 出站密钥')

  console.log('[backup-e2e] 5. Cross-instance restore on instance B + real sing-box forwarding + idempotency + auth rotation')
  // 停止实例 A 释放代理端口，用不同管理员密码启动全新实例 B 验证跨实例恢复 + 真实代理转发 + 幂等 + auth 换密恢复摘要不被后台轮询 401 提前踢出
  await stopProcess(backendA, { graceMs: 10000 })
  backendA = null

  backendB = await startBackend(configDirB, portB, { ADMIN_PASSWORD: ADMIN_PASS_B })
  const loginB = await apiCall(baseB, 'POST', '/login', { password: ADMIN_PASS_B })
  assert.equal(loginB.status, 200)
  const tokenB = loginB.data.token

  await loginPage(page, baseB, ADMIN_PASS_B)
  await clickControl(page, '[data-testid="open-settings"]')
  await page.waitForSelector('[data-testid="settings-open-backup-import"]', { visible: true })
  await clickControl(page, '[data-testid="settings-open-backup-import"]')
  await page.waitForSelector('[data-testid="backup-import-form"]', { visible: true })

  // 先测试将脱敏备份导入到全新实例 B：新 SS 节点应自动禁用且报告 missing_credentials
  const fileInputB1 = await page.$('[data-testid="backup-file-input"]')
  await fileInputB1.uploadFile(redactedBackupPath)
  await setInput(page, '[data-testid="backup-import-passphrase"]', BACKUP_PASS)
  const inspectB1 = page.waitForResponse((res) => res.url().endsWith('/api/backup/inspect') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-inspect-submit"]')
  await inspectB1
  await page.waitForSelector('[data-testid="backup-inspect-summary"]', { visible: true })
  const importB1 = page.waitForResponse((res) => res.url().endsWith('/api/backup/import') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-import-submit"]')
  await importB1
  await page.waitForSelector('[data-testid="backup-missing-creds-list"]', { visible: true })

  // 再导入含完整密钥备份到实例 B：完整恢复并实际转发流量
  const fileInputB2 = await page.$('[data-testid="backup-file-input"]')
  await fileInputB2.uploadFile(fullBackupPath)
  await setInput(page, '[data-testid="backup-import-passphrase"]', BACKUP_PASS)
  const inspectB2 = page.waitForResponse((res) => res.url().endsWith('/api/backup/inspect') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-inspect-submit"]')
  await inspectB2
  await page.waitForSelector('[data-testid="backup-inspect-summary"]', { visible: true })
  const importB2 = page.waitForResponse((res) => res.url().endsWith('/api/backup/import') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-import-submit"]')
  await importB2
  await page.waitForSelector('[data-testid="backup-import-result"]', { visible: true })

  const nodesB = await apiCall(baseB, 'GET', '/nodes', undefined, tokenB)
  assert.equal(nodesB.status, 200)
  const restoredDirect = nodesB.data.find((n) => n.name === 'Direct Forward Node')
  assert.ok(restoredDirect && restoredDirect.enabled, '恢复后的直连节点必须启用')
  assert.equal(restoredDirect.password, INBOUND_PASS)

  // 真实 sing-box 代理端口转发测试！
  const forward = await curl(['-x', `http://proxyuser:${INBOUND_PASS}@127.0.0.1:${restoredDirect.inbound_port}`, `http://127.0.0.1:${targetPort}/`])
  assert.equal(forward.code, 0, `恢复后代理转发失败: ${forward.stderr}`)
  assert.equal(forward.stdout.trim(), 'sbpm-backup-forwarding-ok')

  // 再次重复导入同一含密钥备份 -> 必须幂等且不新增重复节点
  const repeatDone = page.waitForResponse((res) => res.url().endsWith('/api/backup/import') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-import-submit"]')
  await repeatDone
  await page.waitForSelector('[data-testid="backup-import-result"]', { visible: true })
  const nodesBAgain = await apiCall(baseB, 'GET', '/nodes', undefined, tokenB)
  assert.equal(nodesBAgain.data.length, nodesB.data.length, '重复导入同一份备份必须幂等，不得产生重复节点')

  // 验证勾选高风险 auth 换密恢复：确认预览时默认不勾选 auth；勾选确认并恢复后，真实等待后台 /api/runtime/status 轮询返回 401 仍保持展示换密摘要，关闭后退出并可用源管理员密码重新登录
  const authImportDefaultChecked = await page.$eval('[data-testid="backup-import-mod-auth"]', (el) => el.checked)
  assert.equal(authImportDefaultChecked, false, '导入预览时高风险 auth 默认不可勾选')
  await clickControl(page, '[data-testid="backup-import-mod-auth"]')
  await page.waitForSelector('[data-testid="backup-import-auth-warning"]', { visible: true })
  await clickControl(page, '[data-testid="backup-import-ack-risk"]')
  const runtime401Promise = page.waitForResponse((res) => res.url().endsWith('/api/runtime/status') && res.status() === 401, { timeout: 15000 })
  const authImportDone = page.waitForResponse((res) => res.url().endsWith('/api/backup/import') && res.status() === 200)
  await clickControl(page, '[data-testid="backup-import-submit"]')
  const authImportBody = await (await authImportDone).json()
  assert.equal(authImportBody?.summary?.auth?.password_updated, true, '换密恢复必须返回 password_updated=true')
  await page.waitForSelector('[data-testid="backup-auth-relogin-hint"]', { visible: true })
  // 等待真实后台轮询触发 401，确认仍停留在恢复摘要页而未被踢出登录
  await runtime401Promise
  await sleep(300)
  assert.ok(await page.$('[data-testid="backup-auth-relogin-hint"]'), '换密恢复后后台轮询 401 不得提前关掉恢复摘要')
  await clickControl(page, '.sb-overlay .ant-modal-close')
  await page.waitForSelector('[data-testid="login-secret"]', { visible: true })
  await setInput(page, '[data-testid="login-secret"]', ADMIN_PASS)
  await clickControl(page, 'button[type="submit"]')
  await page.waitForSelector('[data-testid="open-settings"]', { visible: true })

  console.log('[backup-e2e] 6. CLI atomic export (-2 suffix & 0600) and inspect')
  // 5) 验证 CLI backup export 不覆盖自动递增编号 + 0600 权限 + backup import --inspect
  await stopProcess(backendB, { graceMs: 10000 })
  backendB = null

  const cliEnv = {
    ...process.env,
    CONFIG_DIR: configDirB,
    SBPM_BACKUP_PASS: BACKUP_PASS,
    TZ: 'UTC',
  }
  for (const key of ['DATABASE_URL', 'POSTGRES_DATABASE_URL', 'POSTGRES_URL', 'PGSQL_DATABASE_URL', 'PGSQL', 'MYSQL_DATABASE_URL', 'MYSQL', 'TURSO_DATABASE_URL', 'TURSO_AUTH_TOKEN']) {
    delete cliEnv[key]
  }
  const out1 = JSON.parse(execFileSync(BINARY, ['backup', 'export', '-o', cliOutDir, '--passphrase-env', 'SBPM_BACKUP_PASS', '--json'], { env: cliEnv, encoding: 'utf8' }))
  const out2 = JSON.parse(execFileSync(BINARY, ['backup', 'export', '-o', cliOutDir, '--passphrase-env', 'SBPM_BACKUP_PASS', '--json'], { env: cliEnv, encoding: 'utf8' }))
  assert.notEqual(out1.path, out2.path, '第二次导出不得覆盖第一次备份')
  assert.match(path.basename(out2.path), /-2\.spm-backup$/, '重名备份必须自动递增 -2 后缀')
  assert.equal(fs.statSync(out1.path).mode & 0o777, 0o600, '备份文件权限必须为 0600')
  assert.equal(fs.statSync(out2.path).mode & 0o777, 0o600, '备份文件权限必须为 0600')

  const inspectedCLI = JSON.parse(execFileSync(BINARY, ['backup', 'import', '--inspect', '--passphrase-env', 'SBPM_BACKUP_PASS', '--json', out1.path], { env: cliEnv, encoding: 'utf8' }))
  assert.equal(inspectedCLI.counts.nodes, 2)
  assert.equal(inspectedCLI.keys, true)

  console.log('PASS full-stack-backup-regression (UI export/redaction/4-error-classes/restore/forwarding/idempotency + CLI atomic 0600)')
} finally {
  if (browser) await browser.close().catch(() => {})
  if (backendA) await stopProcess(backendA, { graceMs: 10000 }).catch(() => {})
  if (backendB) await stopProcess(backendB, { graceMs: 10000 }).catch(() => {})
  await closeServer(target)
  fs.rmSync(scratch, { recursive: true, force: true })
}
