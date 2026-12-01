// 单文件加密备份（导出 / 导入恢复）弹窗。
import { useEffect, useRef, useState } from 'react'
import { Alert, Button, Checkbox, Input, Switch } from 'antd'
import { Download, FileKey2, Lock, ShieldAlert, Upload } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import api from '../core/api'
import { formatDateTime } from '../core/nodeView'
import { Segmented } from './primitives'

const EXPORT_TIMEOUT_MS = 60000
const IMPORT_TIMEOUT_MS = 120000
const CORE_MODULES = ['groups', 'nodes', 'settings']
const ALL_MODULES = ['groups', 'nodes', 'settings', 'auth']

const BACKUP_ERROR_KEYS = {
  not_backup_file: 'backup_err_not_backup_file',
  corrupted_file: 'backup_err_corrupted_file',
  unsupported_version: 'backup_err_unsupported_version',
  invalid_passphrase_or_tampered: 'backup_err_invalid_passphrase',
  corrupted_source_data: 'backup_err_corrupted_source',
  upload_too_large: 'backup_err_upload_too_large',
  runtime_config_rejected: 'backup_err_runtime_rejected',
}

const MODULE_TITLE_KEYS = {
  groups: 'backup_mod_groups',
  nodes: 'backup_mod_nodes',
  settings: 'backup_mod_settings',
  auth: 'backup_mod_auth',
}

const MODULE_DESC_KEYS = {
  groups: 'backup_mod_groups_desc',
  nodes: 'backup_mod_nodes_desc',
  settings: 'backup_mod_settings_desc',
  auth: 'backup_mod_auth_desc',
}

function formatBytes(bytes) {
  const value = Number(bytes || 0)
  if (value < 1024) return `${value} B`
  if (value < 1024 * 1024) return `${(value / 1024).toFixed(1)} KB`
  return `${(value / (1024 * 1024)).toFixed(2)} MB`
}

function triggerFileDownload(filename, content) {
  const blob = new Blob([content], { type: 'application/octet-stream' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = filename || 'spm-backup.spm-backup'
  link.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

function resolveBackupError(error, t) {
  const code = error?.response?.data?.code
  const serverMsg = error?.response?.data?.error
  if (code && Object.hasOwn(BACKUP_ERROR_KEYS, code)) {
    const label = t(BACKUP_ERROR_KEYS[code])
    return serverMsg ? { code, title: label, detail: serverMsg } : { code, title: label, detail: '' }
  }
  return {
    code: code || '',
    title: serverMsg || t('server_error'),
    detail: '',
  }
}

function moduleCountText(mod, counts, t) {
  if (!counts) return ''
  if (mod === 'groups') return t('backup_count_groups', { count: counts.groups ?? 0 })
  if (mod === 'nodes') return t('backup_count_nodes', { count: counts.nodes ?? 0 })
  if (mod === 'settings') return counts.settings ? t('backup_count_included') : t('backup_count_empty')
  if (mod === 'auth') {
    const parts = []
    if (counts.auth_password) parts.push(t('backup_auth_password_tag'))
    if ((counts.auth_sessions ?? 0) > 0) parts.push(t('backup_count_sessions', { count: counts.auth_sessions }))
    return parts.join(' · ') || t('backup_count_empty')
  }
  return ''
}

export function BackupDialogBody({ initialTab = 'export', ctl, onDone, onBusyChange }) {
  const { t } = useTranslation()
  const [mode, setMode] = useState(initialTab === 'import' ? 'import' : 'export')
  const [busy, setBusy] = useState(false)

  const setLocked = (next) => {
    setBusy(next)
    onBusyChange?.(next)
  }

  return (
    <div className="sb-backup" data-testid="backup-dialog">
      <div className="sb-backup__head">
        <Segmented
          label={t('backup_title')}
          value={mode}
          onChange={(next) => { if (!busy) setMode(next) }}
          testId="backup-mode"
          options={[
            { value: 'export', label: t('backup_tab_export') },
            { value: 'import', label: t('backup_tab_import') },
          ]}
        />
      </div>

      {mode === 'export' ? (
        <ExportPane ctl={ctl} busy={busy} setBusy={setLocked} onDone={onDone} />
      ) : (
        <ImportPane ctl={ctl} busy={busy} setBusy={setLocked} onDone={onDone} />
      )}
    </div>
  )
}

function ExportPane({ ctl, busy, setBusy, onDone }) {
  const { t, i18n } = useTranslation()
  const locale = i18n.language?.startsWith('zh') ? 'zh' : 'en'
  const [modules, setModules] = useState(() => [...CORE_MODULES])
  const [includeKeys, setIncludeKeys] = useState(true)
  const [ackRisk, setAckRisk] = useState(false)
  const [passphrase, setPassphrase] = useState('')
  const [confirmPassphrase, setConfirmPassphrase] = useState('')
  const [error, setError] = useState(null)
  const [result, setResult] = useState(null)

  const hasAuth = modules.includes('auth')

  const toggleModule = (mod, checked) => {
    setError(null)
    setModules((prev) => {
      if (checked) return prev.includes(mod) ? prev : [...prev, mod]
      return prev.filter((item) => item !== mod)
    })
    if (mod === 'auth' && !checked) setAckRisk(false)
  }

  const onToggleIncludeKeys = (checked) => {
    setError(null)
    setIncludeKeys(checked)
    if (!checked) {
      setModules((prev) => prev.filter((item) => item !== 'auth'))
      setAckRisk(false)
    }
  }

  const submit = async (event) => {
    event.preventDefault()
    if (busy) return
    if (modules.length === 0) {
      setError({ title: t('backup_select_module_required'), detail: '' })
      return
    }
    if (!passphrase.trim()) {
      setError({ title: t('backup_passphrase_required'), detail: '' })
      return
    }
    if (passphrase !== confirmPassphrase) {
      setError({ title: t('backup_passphrase_mismatch'), detail: '' })
      return
    }
    if (hasAuth && !ackRisk) {
      setError({ title: t('backup_auth_risk_confirm_required'), detail: '' })
      return
    }

    setError(null)
    setBusy(true)
    try {
      const response = await api.post(
        '/backup/export',
        {
          passphrase,
          passphrase_confirm: confirmPassphrase,
          modules,
          include_keys: includeKeys,
          acknowledge_risk: hasAuth ? ackRisk : false,
        },
        { timeout: EXPORT_TIMEOUT_MS }
      )
      const data = response.data
      setResult(data)
      if (data?.content) {
        triggerFileDownload(data.filename, data.content)
      }
      ctl.helpers.notify.success(t('backup_export_success'))
    } catch (err) {
      setError(resolveBackupError(err, t))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="sb-form" onSubmit={submit} data-testid="backup-export-form">
      <p className="sb-dialog-lead">{t('backup_export_lead')}</p>

      {error ? (
        <Alert
          type="error"
          showIcon
          className="sb-gap"
          data-testid="backup-error-alert"
          message={error.title}
          description={error.detail && error.detail !== error.title ? error.detail : undefined}
        />
      ) : null}

      <section className="sb-form-section">
        <h3 className="sb-form-section__title">{t('backup_modules_heading')}</h3>
        <div className="sb-backup__modules">
          {ALL_MODULES.map((mod) => {
            const isAuth = mod === 'auth'
            const checked = modules.includes(mod)
            const disabled = busy || (isAuth && !includeKeys)
            return (
              <Checkbox
                key={mod}
                className={`sb-backup__mod${checked ? ' is-selected' : ''}${isAuth ? ' is-risk' : ''}${disabled ? ' is-disabled' : ''}`}
                checked={checked}
                disabled={disabled}
                data-testid={`backup-export-mod-${mod}`}
                onChange={(event) => toggleModule(mod, event.target.checked)}
              >
                <span className="sb-backup__mod-text">
                  <strong className="sb-inline">
                    <span>{t(MODULE_TITLE_KEYS[mod])}</span>
                    {isAuth ? <span className="sb-tls-badge is-bad">{t('backup_high_risk_badge')}</span> : null}
                  </strong>
                  <span>{isAuth && !includeKeys ? t('backup_auth_requires_keys') : t(MODULE_DESC_KEYS[mod])}</span>
                </span>
              </Checkbox>
            )
          })}
        </div>

        {hasAuth ? (
          <div className="sb-backup__risk-box sb-gap" data-testid="backup-export-auth-warning">
            <Alert
              type="warning"
              showIcon
              icon={<ShieldAlert size={16} strokeWidth={1.8} />}
              message={t('backup_auth_risk_title')}
              description={t('backup_auth_risk_desc')}
            />
            <Checkbox
              checked={ackRisk}
              disabled={busy}
              data-testid="backup-export-ack-risk"
              onChange={(event) => {
                setAckRisk(event.target.checked)
                setError(null)
              }}
            >
              {t('backup_auth_risk_ack')}
            </Checkbox>
          </div>
        ) : null}
      </section>

      <section className="sb-form-section">
        <h3 className="sb-form-section__title">{t('backup_security_heading')}</h3>
        <div className="sb-setting-row">
          <div className="sb-setting-row__text">
            <strong>{t('backup_include_keys_label')}</strong>
            <span>{includeKeys ? t('backup_include_keys_on_desc') : t('backup_include_keys_off_desc')}</span>
          </div>
          <Switch
            checked={includeKeys}
            disabled={busy}
            aria-label={t('backup_include_keys_label')}
            data-testid="backup-include-keys"
            onChange={onToggleIncludeKeys}
          />
        </div>

        <div className="sb-form-grid">
          <div className="sb-backup__field">
            <label htmlFor="sb-backup-pass" className="sb-backup__label">{t('backup_passphrase')}</label>
            <Input.Password
              id="sb-backup-pass"
              value={passphrase}
              disabled={busy}
              autoComplete="new-password"
              placeholder={t('backup_passphrase_placeholder')}
              data-testid="backup-export-passphrase"
              onChange={(event) => {
                setPassphrase(event.target.value)
                setError(null)
              }}
            />
          </div>
          <div className="sb-backup__field">
            <label htmlFor="sb-backup-pass-confirm" className="sb-backup__label">{t('backup_passphrase_confirm')}</label>
            <Input.Password
              id="sb-backup-pass-confirm"
              value={confirmPassphrase}
              disabled={busy}
              autoComplete="new-password"
              placeholder={t('backup_passphrase_confirm_placeholder')}
              data-testid="backup-export-passphrase-confirm"
              onChange={(event) => {
                setConfirmPassphrase(event.target.value)
                setError(null)
              }}
            />
          </div>
        </div>
        <p className="sb-form-note">{t('backup_passphrase_hint')}</p>
      </section>

      {result ? (
        <section className="sb-backup__result" data-testid="backup-export-result">
          <div className="sb-inline-card">
            <span className="sb-tls-card__icon"><FileKey2 size={18} strokeWidth={1.75} /></span>
            <div className="sb-inline-card__text">
              <strong className="mono">{result.filename}</strong>
              <span>
                {[
                  formatBytes(result.size_bytes),
                  formatDateTime(result.created, locale),
                  result.keys ? t('backup_keys_included_badge') : t('backup_keys_stripped_badge'),
                ].join(' · ')}
              </span>
            </div>
            <Button
              size="small"
              icon={<Download size={14} strokeWidth={1.75} />}
              onClick={() => triggerFileDownload(result.filename, result.content)}
              data-testid="backup-export-redownload"
            >
              {t('backup_redownload')}
            </Button>
          </div>
          <dl className="sb-fields sb-fields--3 sb-gap">
            <div className="sb-field"><dt>{t('backup_mod_groups')}</dt><dd className="mono">{result.counts?.groups ?? 0}</dd></div>
            <div className="sb-field"><dt>{t('backup_mod_nodes')}</dt><dd className="mono">{result.counts?.nodes ?? 0}</dd></div>
            <div className="sb-field">
              <dt>{t('backup_mod_settings')}</dt>
              <dd>{result.counts?.settings ? t('backup_count_included') : '—'}</dd>
            </div>
          </dl>
          {result.modules?.includes('auth') ? (
            <p className="sb-form-note sb-gap">
              {`${t('backup_mod_auth')}: ${moduleCountText('auth', result.counts, t)}`}
            </p>
          ) : null}
        </section>
      ) : null}

      <div className="sb-form-footer">
        <Button onClick={onDone} disabled={busy}>{result ? t('close') : t('cancel')}</Button>
        <Button type="primary" htmlType="submit" icon={<Lock size={14} strokeWidth={1.8} />} loading={busy} data-testid="backup-export-submit">
          {t('backup_export_action')}
        </Button>
      </div>
    </form>
  )
}

function ImportPane({ ctl, busy, setBusy, onDone }) {
  const { t, i18n } = useTranslation()
  const locale = i18n.language?.startsWith('zh') ? 'zh' : 'en'
  const fileInputRef = useRef(null)
  const [file, setFile] = useState(null)
  const [passphrase, setPassphrase] = useState('')
  const [inspected, setInspected] = useState(null)
  const [selectedModules, setSelectedModules] = useState([])
  const [ackRisk, setAckRisk] = useState(false)
  const [dragging, setDragging] = useState(false)
  const [error, setError] = useState(null)
  const [result, setResult] = useState(null)
  const mountedRef = useRef(true)
  const authReloginRef = useRef(false)
  const onPasswordChangedRef = useRef(ctl.helpers.onPasswordChanged)
  useEffect(() => {
    onPasswordChangedRef.current = ctl.helpers.onPasswordChanged
  }, [ctl.helpers.onPasswordChanged])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      api.setSuppressUnauthorized(false)
      if (authReloginRef.current) {
        authReloginRef.current = false
        onPasswordChangedRef.current?.()
      }
    }
  }, [])

  const handleFile = (nextFile) => {
    setFile(nextFile || null)
    setInspected(null)
    setSelectedModules([])
    setAckRisk(false)
    setResult(null)
    setError(null)
  }

  const runInspect = async () => {
    if (busy) return
    if (!file) {
      setError({ title: t('backup_file_required'), detail: '' })
      return
    }
    if (!passphrase.trim()) {
      setError({ title: t('backup_passphrase_required'), detail: '' })
      return
    }

    setError(null)
    setResult(null)
    setBusy(true)
    try {
      const formData = new FormData()
      formData.append('file', file)
      formData.append('passphrase', passphrase)
      const response = await api.post('/backup/inspect', formData, { timeout: EXPORT_TIMEOUT_MS })
      const meta = response.data
      setInspected(meta)
      const available = Array.isArray(meta?.modules) ? meta.modules : []
      setSelectedModules(available.filter((mod) => mod !== 'auth'))
      setAckRisk(false)
    } catch (err) {
      setInspected(null)
      setError(resolveBackupError(err, t))
    } finally {
      setBusy(false)
    }
  }

  const runImport = async () => {
    if (busy || !file || !inspected) return
    if (selectedModules.length === 0) {
      setError({ title: t('backup_select_module_required'), detail: '' })
      return
    }
    const wantsAuth = selectedModules.includes('auth')
    if (wantsAuth && !ackRisk) {
      setError({ title: t('backup_auth_risk_confirm_required'), detail: '' })
      return
    }

    setError(null)
    setBusy(true)
    if (wantsAuth) api.setSuppressUnauthorized(true)
    try {
      const formData = new FormData()
      formData.append('file', file)
      formData.append('passphrase', passphrase)
      formData.append('modules', selectedModules.join(','))
      formData.append('acknowledge_risk', wantsAuth ? 'true' : 'false')
      const response = await api.post('/backup/import', formData, { timeout: IMPORT_TIMEOUT_MS })
      if (!mountedRef.current) return
      const data = response.data
      setResult(data)
      ctl.helpers.notify.success(t('backup_import_success'))
      if (data?.summary?.auth?.password_updated) {
        authReloginRef.current = true
      } else {
        if (!authReloginRef.current) api.setSuppressUnauthorized(false)
        await ctl.refreshAll()
      }
    } catch (err) {
      if (!mountedRef.current) return
      if (!authReloginRef.current) api.setSuppressUnauthorized(false)
      setError(resolveBackupError(err, t))
    } finally {
      if (mountedRef.current) setBusy(false)
    }
  }

  const availableModules = Array.isArray(inspected?.modules) ? inspected.modules : []
  const wantsAuth = selectedModules.includes('auth')

  return (
    <div className="sb-form" data-testid="backup-import-form">
      <p className="sb-dialog-lead">{t('backup_import_lead')}</p>

      {error ? (
        <Alert
          type="error"
          showIcon
          className="sb-gap"
          data-testid="backup-error-alert"
          message={error.title}
          description={error.detail && error.detail !== error.title ? error.detail : undefined}
        />
      ) : null}

      <section className="sb-form-section">
        <h3 className="sb-form-section__title">{t('backup_step_decrypt')}</h3>
        <div
          className={`sb-dropzone${dragging ? ' is-dragging' : ''}${file ? ' has-file' : ''}`}
          onDragOver={(event) => {
            event.preventDefault()
            if (!busy) setDragging(true)
          }}
          onDragLeave={() => setDragging(false)}
          onDrop={(event) => {
            event.preventDefault()
            setDragging(false)
            if (busy) return
            const dropped = event.dataTransfer?.files?.[0]
            if (dropped) handleFile(dropped)
          }}
        >
          <input
            ref={fileInputRef}
            type="file"
            accept=".spm-backup,.json"
            className="sb-sr-only"
            disabled={busy}
            data-testid="backup-file-input"
            onChange={(event) => handleFile(event.target.files?.[0] || null)}
          />
          <div className="sb-dropzone__info">
            <Upload size={18} strokeWidth={1.75} aria-hidden="true" />
            <div className="sb-inline-card__text">
              <strong className={file ? 'mono' : undefined}>{file ? file.name : t('backup_file_drop_title')}</strong>
              <span>{file ? formatBytes(file.size) : t('backup_file_drop_hint')}</span>
            </div>
          </div>
          <Button size="small" disabled={busy} onClick={() => fileInputRef.current?.click()} data-testid="backup-file-pick">
            {file ? t('backup_file_change') : t('backup_file_choose')}
          </Button>
        </div>

        <div className="sb-backup__decrypt-row sb-gap">
          <Input.Password
            value={passphrase}
            disabled={busy}
            autoComplete="current-password"
            placeholder={t('backup_passphrase_placeholder')}
            aria-label={t('backup_passphrase')}
            data-testid="backup-import-passphrase"
            onChange={(event) => {
              setPassphrase(event.target.value)
              setInspected(null)
              setResult(null)
              setError(null)
            }}
            onPressEnter={() => void runInspect()}
          />
          <Button
            type={inspected ? 'default' : 'primary'}
            loading={busy && !inspected}
            disabled={busy}
            onClick={() => void runInspect()}
            data-testid="backup-inspect-submit"
          >
            {t('backup_inspect_action')}
          </Button>
        </div>
      </section>

      {inspected ? (
        <section className="sb-form-section" data-testid="backup-inspect-summary">
          <h3 className="sb-form-section__title">{t('backup_step_select_modules')}</h3>
          <dl className="sb-fields sb-fields--3">
            <div className="sb-field"><dt>{t('backup_created_at')}</dt><dd className="mono">{formatDateTime(inspected.created, locale)}</dd></div>
            <div className="sb-field"><dt>{t('backup_source_app')}</dt><dd className="mono">{inspected.app || '—'}</dd></div>
            <div className="sb-field">
              <dt>{t('backup_keys_status')}</dt>
              <dd>
                <span className={`sb-tls-badge ${inspected.keys ? 'is-ok' : 'is-bad'}`}>
                  {inspected.keys ? t('backup_keys_included_badge') : t('backup_keys_stripped_badge')}
                </span>
              </dd>
            </div>
          </dl>

          {!inspected.keys ? (
            <Alert type="info" showIcon className="sb-gap" message={t('backup_no_keys_import_note')} />
          ) : null}

          <div className="sb-backup__modules sb-gap">
            {availableModules.map((mod) => {
              const isAuth = mod === 'auth'
              const checked = selectedModules.includes(mod)
              return (
                <Checkbox
                  key={mod}
                  className={`sb-backup__mod${checked ? ' is-selected' : ''}${isAuth ? ' is-risk' : ''}`}
                  checked={checked}
                  disabled={busy}
                  data-testid={`backup-import-mod-${mod}`}
                  onChange={(event) => {
                    const nextChecked = event.target.checked
                    setError(null)
                    setSelectedModules((prev) => (nextChecked ? [...new Set([...prev, mod])] : prev.filter((item) => item !== mod)))
                    if (isAuth && !nextChecked) setAckRisk(false)
                  }}
                >
                  <span className="sb-backup__mod-text">
                    <strong className="sb-inline">
                      <span>{t(MODULE_TITLE_KEYS[mod])}</span>
                      <span className="sb-dim mono">{moduleCountText(mod, inspected.counts, t)}</span>
                      {isAuth ? <span className="sb-tls-badge is-bad">{t('backup_high_risk_badge')}</span> : null}
                    </strong>
                    <span>{t(MODULE_DESC_KEYS[mod])}</span>
                  </span>
                </Checkbox>
              )
            })}
          </div>

          <p className="sb-form-note sb-gap">{t('backup_local_preserved_note')}</p>

          {wantsAuth ? (
            <div className="sb-backup__risk-box sb-gap" data-testid="backup-import-auth-warning">
              <Alert
                type="warning"
                showIcon
                icon={<ShieldAlert size={16} strokeWidth={1.8} />}
                message={t('backup_import_auth_risk_title')}
                description={t('backup_import_auth_risk_desc')}
              />
              <Checkbox
                checked={ackRisk}
                disabled={busy}
                data-testid="backup-import-ack-risk"
                onChange={(event) => {
                  setAckRisk(event.target.checked)
                  setError(null)
                }}
              >
                {t('backup_auth_risk_ack')}
              </Checkbox>
            </div>
          ) : null}
        </section>
      ) : null}

      {result ? <ImportResultView result={result} t={t} /> : null}

      <div className="sb-form-footer">
        <Button onClick={onDone} disabled={busy}>
          {result ? t('close') : t('cancel')}
        </Button>
        {inspected ? (
          <Button
            type="primary"
            loading={busy}
            disabled={busy || selectedModules.length === 0}
            onClick={() => void runImport()}
            data-testid="backup-import-submit"
          >
            {t('backup_import_action')}
          </Button>
        ) : null}
      </div>
    </div>
  )
}

function ImportResultView({ result, t }) {
  const groups = result.summary?.groups
  const nodes = result.summary?.nodes
  const settings = result.summary?.settings
  const auth = result.summary?.auth
  const skipped = Array.isArray(result.skipped) ? result.skipped : []
  const missingCreds = Array.isArray(result.missing_credentials) ? result.missing_credentials : []
  const warnings = Array.isArray(result.warnings) ? result.warnings : []
  const backupPaths = Array.isArray(result.backup_paths) ? result.backup_paths : []

  return (
    <section className="sb-form-section sb-backup__result" data-testid="backup-import-result">
      <h3 className="sb-form-section__title">{t('backup_import_result_title')}</h3>

      <dl className="sb-fields">
        {groups ? (
          <div className="sb-field">
            <dt>{t('backup_mod_groups')}</dt>
            <dd className="mono">{t('backup_entity_counts', { added: groups.added ?? 0, replaced: groups.replaced ?? 0, skipped: groups.skipped ?? 0 })}</dd>
          </div>
        ) : null}
        {nodes ? (
          <div className="sb-field">
            <dt>{t('backup_mod_nodes')}</dt>
            <dd className="mono">{t('backup_entity_counts', { added: nodes.added ?? 0, replaced: nodes.replaced ?? 0, skipped: nodes.skipped ?? 0 })}</dd>
          </div>
        ) : null}
        {settings ? (
          <div className="sb-field">
            <dt>{t('backup_mod_settings')}</dt>
            <dd>{settings.updated ? t('backup_settings_applied') : t('backup_settings_unchanged')}</dd>
          </div>
        ) : null}
        {auth && (auth.password_updated || (auth.sessions_added ?? 0) > 0 || (auth.sessions_deduped ?? 0) > 0) ? (
          <div className="sb-field">
            <dt>{t('backup_mod_auth')}</dt>
            <dd className="mono">
              {t('backup_auth_result_counts', {
                added: auth.sessions_added ?? 0,
                deduped: auth.sessions_deduped ?? 0,
              })}
            </dd>
          </div>
        ) : null}
      </dl>

      {auth?.password_updated ? (
        <Alert type="warning" showIcon className="sb-gap" data-testid="backup-auth-relogin-hint" message={t('backup_auth_relogin_hint')} />
      ) : null}

      {skipped.length > 0 ? (
        <Alert
          type="warning"
          showIcon
          className="sb-gap"
          data-testid="backup-skipped-list"
          message={t('backup_skipped_heading', { count: skipped.length })}
          description={
            <ul className="sb-error-list">
              {skipped.map((item, idx) => (
                <li key={`${item.module}-${item.id}-${idx}`}>
                  <code className="mono">{`${item.module}${item.id ? ` #${item.id}` : ''}${item.name ? ` · ${item.name}` : ''}`}</code>
                  <span>{item.reason}</span>
                </li>
              ))}
            </ul>
          }
        />
      ) : null}

      {missingCreds.length > 0 ? (
        <Alert
          type="info"
          showIcon
          className="sb-gap"
          data-testid="backup-missing-creds-list"
          message={t('backup_missing_creds_heading', { count: missingCreds.length })}
          description={
            <ul className="sb-error-list">
              {missingCreds.map((item, idx) => (
                <li key={`${item.module}-${item.id}-${idx}`}>
                  <code className="mono">{`${item.module}${item.id ? ` #${item.id}` : ''}${item.name ? ` · ${item.name}` : ''}`}</code>
                  <span>
                    {`${t('backup_missing_fields_label')}: ${(item.fields || []).join(', ')}${item.auto_disabled ? ` (${t('backup_auto_disabled_tag')})` : ''}`}
                  </span>
                </li>
              ))}
            </ul>
          }
        />
      ) : null}

      {warnings.length > 0 ? (
        <Alert
          type="warning"
          showIcon
          className="sb-gap"
          data-testid="backup-warnings-list"
          message={t('backup_warnings_heading', { count: warnings.length })}
          description={
            <ul className="sb-error-list">
              {warnings.map((item, idx) => (
                <li key={idx}><span>{item}</span></li>
              ))}
            </ul>
          }
        />
      ) : null}

      {backupPaths.length > 0 ? (
        <div className="sb-backup__paths sb-gap" data-testid="backup-local-paths">
          <strong>{t('backup_local_backup_paths')}</strong>
          <ul className="sb-error-list">
            {backupPaths.map((item, idx) => (
              <li key={idx}><code className="mono">{item}</code></li>
            ))}
          </ul>
        </div>
      ) : null}
    </section>
  )
}
