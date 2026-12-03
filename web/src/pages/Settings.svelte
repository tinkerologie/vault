<script>
  import { tabFromKey } from '../lib/tabs.js'
  import { onMount } from 'svelte'
  import { api, isReplicaMode } from '../lib/api.js'
  import { formatBytes, formatDate, snapshotMigrationMessage } from '../lib/utils.js'
  import { copyText } from '../lib/clipboard.js'
  import { getStyle, setStyle, getMode, setMode, getIsModeLocked } from '../lib/theme.svelte.js'
  import { isEmbedded } from '../lib/runtime-config.js'
  import { isRemoteKeyClient } from '../lib/auth.svelte.js'
  import ApiKeyLocalOnlyNotice from '../components/ApiKeyLocalOnlyNotice.svelte'
  import AssistantKeys from '../components/AssistantKeys.svelte'
  import { scrollHostTo } from '../lib/embed.js'
  import Toast from '../components/Toast.svelte'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import Spinner from '../components/Spinner.svelte'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import PathBrowser from '../components/PathBrowser.svelte'
  import Tooltip from '../components/Tooltip.svelte'
  import RetryDelaysEditor from '../components/RetryDelaysEditor.svelte'
  import ChangelogModal from '../components/ChangelogModal.svelte'
  import { setAnomalyEnabled, setReplicationEnabled } from '../lib/settings.svelte.js'
  import PasswordInput from '../components/PasswordInput.svelte'
  import { getSubpath, navigate, onBeforeLeave } from '../lib/router.svelte.js'
  import { snapshot, guardUnload } from '../lib/unsaved.js'
  import { ICONS, ITEM_TYPE_ICONS } from '../lib/icons.js'
  import Switch from '../components/Switch.svelte'

  let loading = $state(true)
  let health = $state(null)
  /** @type {Record<string, string>} */
  let settings = $state({})
  let saving = $state(false)
  let toast = $state({ message: '', type: 'info', key: 0 })

  // Replica instances are read-only: keep general/notification config visible
  // but non-editable so operators can still read the current values.
  const readOnly = isReplicaMode()

  // Tab navigation. The tab lives in the URL (#/settings/security), so docs,
  // toasts and other pages can link to it and Back/Forward move between tabs
  // (#712). '#/settings' and unknown tabs show General.
  const tabs = [
    { id: 'general', label: 'General' },
    { id: 'security', label: 'Security' },
    { id: 'notifications', label: 'Notifications' },
    { id: 'reference', label: 'Reference' },
  ]
  /** @type {string} */
  let activeTab = $derived(tabs.some((t) => t.id === getSubpath()) ? getSubpath() : 'general')

  // A click adds a history entry; arrow keys replace it, so walking the tab
  // list with the keyboard doesn't fill Back with every tab passed.
  function selectTab(id, { replace = false } = {}) {
    if (id === activeTab && getSubpath() === id) return
    navigate(`/settings/${id}`, { replace })
  }

  // Jump-list for the long General tab (issue #208 / E11). Everyday settings up
  // front, power-user knobs after; clicking scrolls to the section's card.
  const generalSections = [
    { id: 'set-appearance', label: 'Appearance' },
    { id: 'set-targets', label: 'Backup Targets' },
    { id: 'set-retry', label: 'Retry Policy' },
    { id: 'set-throttle', label: 'Upload Throttling' },
    { id: 'set-dedup', label: 'Dedup' },
    { id: 'set-anomaly', label: 'Anomaly Detection' },
    { id: 'set-logging', label: 'Logging' },
    { id: 'set-history', label: 'History Retention' },
    { id: 'set-server', label: 'Server Info' },
    { id: 'set-database', label: 'Database' },
    { id: 'set-memory', label: 'Memory' },
    { id: 'set-diagnostics', label: 'Diagnostics' },
    { id: 'set-about', label: 'About' },
  ]
  function onTabKeydown(e) {
    const next = tabFromKey(e, tabs.map((t) => t.id), activeTab)
    if (!next) return
    e.preventDefault()
    selectTab(next, { replace: true })
    document.getElementById(`settings-tab-${next}`)?.focus()
  }

  // Height of the sticky Jump-to bar. Fields and cards scroll clear of it
  // when focused or jumped to (#715).
  let stickyHeight = $state(0)
  // Measured on mount and on resize (the bar wraps at narrow widths). Not
  // bind:offsetHeight, which needs ResizeObserver.
  function measureHeight(node) {
    const measure = () => { stickyHeight = node.offsetHeight }
    measure()
    window.addEventListener('resize', measure)
    return { destroy: () => window.removeEventListener('resize', measure) }
  }

  function jumpToSetting(id) {
    const el = document.getElementById(id)
    if (!el) return
    const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
    const stickyBar = el.closest('main')?.querySelector('.sticky')
    if (isEmbedded()) {
      // Nothing in the frame scrolls: the host page does.
      scrollHostTo(el.getBoundingClientRect().top - (stickyBar ? stickyBar.offsetHeight : 0))
      el.setAttribute('tabindex', '-1')
      el.focus({ preventScroll: true })
      return
    }
    // Scroll ONLY the <main> scroll container. scrollIntoView() also scrolls the
    // document — a programmatically-scrollable overflow:hidden box on tall pages
    // — shoving the whole app up so the sticky Jump-to bar leaves the viewport
    // and empty space shows below (the Diagnostics-jump bug). Offset by the
    // sticky bar's height so the target isn't hidden under it.
    const main = el.closest('main')
    if (main) {
      const offset = stickyBar ? stickyBar.offsetHeight : 0
      const top = main.scrollTop + el.getBoundingClientRect().top - main.getBoundingClientRect().top - offset
      main.scrollTo({ top: Math.max(0, top), behavior: reduce ? 'auto' : 'smooth' })
    } else {
      el.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'start' })
    }
    // Move focus so keyboard / screen-reader users land in the target section
    // (preventScroll so focusing can't re-scroll the document).
    el.setAttribute('tabindex', '-1')
    el.focus({ preventScroll: true })
  }

  // Encryption state
  let encryptionEnabled = $state(false)
  let encPassphrase = $state('')
  let encConfirm = $state('')
  let encSaving = $state(false)
  let showEncPassphrase = $state(false)
  let showChangePassphrase = $state(false)
  let confirmEncRemoval = $state(false)
  let revealedPassphrase = $state('')
  let showingPassphrase = $state(false)
  let loadingPassphrase = $state(false)
  let changingPassphrase = $state(false)
  let encMismatch = $derived(!!encPassphrase && !!encConfirm && encPassphrase !== encConfirm)
  let changeNewPass = $state('')
  let changeConfirmPass = $state('')
  let changeMismatch = $derived(!!changeNewPass && !!changeConfirmPass && changeNewPass !== changeConfirmPass)

  // Staging state
  let stagingInfo = $state(null)
  let stagingOverrideInput = $state('')
  let stagingSaving = $state(false)

  // Database info state
  let databaseInfo = $state(null)
  let snapshotPathInput = $state('')
  let snapshotPathSaving = $state(false)
  let usbBackupSaving = $state(false)
  let usbBackupEnabled = $derived(databaseInfo?.usb_backup_enabled !== false)
  let usbBackupWarning = $state('')
  let usbBackupError = $state('')

  // History retention state
  let historyRetention = $state('365')
  let historyRetentionSaving = $state(false)

  // Appdata path state
  let appdataPath = $state('')
  let appdataDefault = $state('/mnt/user/appdata')
  let appdataSaving = $state(false)

  // Discord state
  let discordWebhookUrl = $state('')
  let discordNotifyOn = $state('always')
  let discordBotUsername = $state('')
  let discordBotAvatarUrl = $state('')
  let discordMentionRoleId = $state('')
  let discordMentionOn = $state('never')
  let discordSaving = $state(false)
  let discordTesting = $state(false)

  // Diagnostics state
  let diagnosticsDownloading = $state(false)

  // Memory card (issue #500): a snapshot from GET /settings/runtime, loaded
  // on demand (no polling) plus the memory_limit_mb setting.
  let runtimeInfo = $state(null)
  let runtimeLoading = $state(false)
  let memoryLimitMb = $state('')
  let memoryLimitSaving = $state(false)

  // Retry policy state (Task 11 – resilience hardening). Backend stores the
  // delays as a JSON-encoded array string in the settings table. The
  // RetryDelaysEditor component handles parsing/serialising and only ever
  // emits a valid JSON array string (or '' for "unset"), so no client-side
  // validator is needed any more.
  let retryMax = $state('')
  // Adaptive upload throttle (issue #237)
  let autoThrottleEnabled = $state(false)
  let autoThrottleLink = $state('')
  let autoThrottleFloor = $state('')
  let autoThrottleSaving = $state(false)
  let retryDelays = $state('')
  let retrySaving = $state(false)
  // Global exclusions (issue #257) and Docker-label exclusions (issue #258).
  // Edited as one path per line — friendlier than hand-writing JSON — and
  // converted to/from the stored JSON array on load and save.
  let globalExcludes = $state('')
  let labelExclusionsEnabled = $state(true)
  let exclusionsSaving = $state(false)
  // Multi-line placeholder needs to be a binding, not an inline literal.
  const excludePlaceholder = '/tmp\n/config/cache\n*.sock'

  // Compaction threshold state. Backend stores as a fractional string "0.0".."1.0";
  // the UI exposes it as an integer percentage 0..100.
  let compactionThreshold = $state('')
  let compactionSaving = $state(false)

  // API Key state
  let apiKeyEnabled = $state(false)
  let apiKeyRevealed = $state('')
  let apiKeyShowing = $state(false)
  let apiKeyLoading = $state(false)
  let apiKeyGenerating = $state(false)
  let apiKeyRevoking = $state(false)
  let confirmApiKeyRevoke = $state(false)

  // About card state (merged into the existing "About Vault" card).
  /** @type {Array<{ version: string, date?: string, sections: Record<string, string[]> }>} */
  let releases = $state([])
  /** @type {{ tag: string, published_at: string, url: string } | null} */
  let latest = $state(null)
  let currentVersion = $state('dev')
  let aboutLoading = $state(true)
  let aboutModalOpen = $state(false)

  // Strip a leading "v" so a daemon-reported "2026.05.02" matches a
  // GitHub tag like "v2026.05.02" before comparing.
  /** @param {string | undefined} v */
  function normalizeVersion(v) {
    if (!v) return ''
    return String(v).replace(/^v/i, '')
  }

  const aboutStatus = $derived.by(() => {
    if (currentVersion === 'dev') {
      return { kind: 'dev', label: 'Development build', note: '' }
    }
    if (latest === null) {
      return { kind: 'unknown', label: '', note: 'Update status unknown.' }
    }
    // YYYY.MM.PATCH versions are zero-padded so plain string compare is
    // chronologically correct (e.g. "2026.05.03" < "2026.05.10"). Use
    // ordering instead of equality so a daemon ahead of the latest
    // GitHub release (freshly-tagged build before the release publishes,
    // or a development build) is treated as up-to-date / pre-release
    // rather than the misleading "Update available".
    const cur = normalizeVersion(currentVersion)
    const tag = normalizeVersion(latest.tag)
    if (cur === tag) {
      return { kind: 'ok', label: 'Up to date', note: '' }
    }
    if (cur > tag) {
      return { kind: 'ok', label: 'Pre-release', note: `Latest published: ${latest.tag}` }
    }
    return { kind: 'update', label: 'Update available', note: `Latest: ${latest.tag}` }
  })

  const aboutReleasedNote = $derived.by(() => {
    if (!latest) return ''
    const d = new Date(latest.published_at)
    if (Number.isNaN(d.getTime())) return ''
    const diff = Math.max(0, Math.round((Date.now() - d.getTime()) / 86400000))
    if (diff === 0) return 'Released today.'
    if (diff === 1) return 'Released 1 day ago.'
    return `Released ${diff} days ago.`
  })

  const aboutBadgeClass = $derived(
    aboutStatus.kind === 'ok'
      ? 'bg-hue-emerald-bg/15 text-hue-emerald'
      : aboutStatus.kind === 'update'
        ? 'bg-hue-orange-bg/15 text-hue-orange'
        : 'bg-surface text-text-muted',
  )

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  onMount(async () => {
    try {
      const [h, s, enc, staging, dbInfo, apiKeyStatus, changelog, latestRelease, appdataInfo] = await Promise.all([
        api.health(),
        api.getSettings(),
        api.getEncryptionStatus(),
        api.getStagingInfo().catch(() => null),
        api.getDatabaseInfo().catch(() => null),
        api.getAPIKeyStatus().catch(() => null),
        api.getChangelog().catch(() => []),
        api.getLatestRelease().catch(() => null),
        api.getAppdataPath().catch(() => null),
      ])
      health = h
      settings = s || {}
      encryptionEnabled = enc?.encryption_enabled || false
      apiKeyEnabled = apiKeyStatus?.enabled || false
      stagingInfo = staging
      stagingOverrideInput = staging?.override || ''
      if (appdataInfo) {
        appdataPath = appdataInfo.path || appdataInfo.default || '/mnt/user/appdata'
        appdataDefault = appdataInfo.default || '/mnt/user/appdata'
      } else {
        appdataPath = s?.appdata_path || '/mnt/user/appdata'
      }
      discordWebhookUrl = s?.discord_webhook_url || ''
      discordNotifyOn = s?.discord_notify_on || 'always'
      discordBotUsername = s?.discord_bot_username || ''
      discordBotAvatarUrl = s?.discord_bot_avatar_url || ''
      discordMentionRoleId = s?.discord_mention_role_id || ''
      discordMentionOn = s?.discord_mention_on || 'never'
      databaseInfo = dbInfo
      snapshotPathInput = dbInfo?.snapshot_path_override || ''
      historyRetention = String(s.history_retention_days ?? '365')
      retryMax = s?.retry_max_default ?? ''
      memoryLimitMb = s?.memory_limit_mb ?? '0'
      retryDelays = s?.retry_delays_default ?? ''
      autoThrottleEnabled = s?.auto_throttle_enabled === 'true'
      autoThrottleLink = s?.auto_throttle_link_mbps ?? ''
      autoThrottleFloor = s?.auto_throttle_floor_mbps ?? ''
      globalExcludes = parseExcludeList(s?.global_exclude_paths)
      labelExclusionsEnabled = s?.label_exclusions_enabled !== 'false'
      // Anomaly detection settings (Task 19)
      anomalyEnabled = s?.anomaly_detection_enabled !== 'false'
      anomalySensitivityDefault = s?.anomaly_sensitivity_default || 'balanced'
      anomalyNotifyMinSeverity = s?.anomaly_notify_min_severity || 'critical'
      // Replication enable (mirrors settings.svelte.js derive).
      if (s?.replication_enabled === 'true') {
        replicationEnabledSetting = true
      } else if (s?.replication_enabled === 'false') {
        replicationEnabledSetting = false
      } else {
        const replSources = await api.listReplicationSources().catch(() => [])
        replicationEnabledSetting = Array.isArray(replSources) && replSources.length > 0
      }
      // Logging settings (Issue #346)
      logLevel = s?.log_level || 'info'
      // Storage verbose logging (Task 12 – storage resilience)
      storageVerboseLogging = s?.storage_verbose_logging === 'true'
      // Stored as a fraction "0.0".."1.0"; UI shows it as an integer percentage 0..100.
      const rawRatio = s?.dedup_compaction_min_dead_ratio
      if (rawRatio !== undefined && rawRatio !== null && rawRatio !== '') {
        const f = Number.parseFloat(rawRatio)
        if (Number.isFinite(f)) {
          compactionThreshold = String(Math.round(f * 100))
        }
      }
      markSaved(...Object.keys(sections))
      currentVersion = (h && h.version) || 'dev'
      releases = changelog
      latest = latestRelease
      // Not awaited: the memory card fills in when the snapshot arrives,
      // and a daemon without a diagnostics collector simply leaves it empty.
      api.getRuntime().then((r) => { runtimeInfo = r }).catch(() => {})
    } catch (e) {
      console.error('Settings load error:', e)
    } finally {
      loading = false
      aboutLoading = false
    }
  })

  async function toggleNotifications() {
    if (readOnly) return
    const isEnabled = settings.notifications_enabled !== 'false'
    const newVal = isEnabled ? 'false' : 'true'
    saving = true
    try {
      settings = await api.updateSettings({ notifications_enabled: newVal })
      showToast(newVal === 'true' ? 'Notifications enabled' : 'Notifications disabled', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      saving = false
    }
  }

  async function toggleBackupTarget(key) {
    if (readOnly) return
    const isEnabled = settings[key] !== 'false'
    const newVal = isEnabled ? 'false' : 'true'
    saving = true
    try {
      settings = await api.updateSettings({ [key]: newVal })
      const labels = { container_backup_enabled: 'Containers', vm_backup_enabled: 'Virtual Machines', folder_backup_enabled: 'Folders & Files', flash_backup_enabled: 'Flash Drive' }
      showToast(`${labels[key]} backup tracking ${newVal === 'true' ? 'enabled' : 'disabled'}`, 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      saving = false
    }
  }

  async function toggleBackupRule() {
    if (readOnly) return
    const newVal = settings.backup_rule_enabled === 'false' ? 'true' : 'false'
    saving = true
    try {
      settings = await api.updateSettings({ backup_rule_enabled: newVal })
      showToast(`3-2-1 Backup Rule ${newVal === 'true' ? 'shown' : 'hidden'} on Dashboard`, 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      saving = false
    }
  }

  async function saveDiscordSettings() {
    if (readOnly) return
    discordSaving = true
    const sent = sending('discord')
    try {
      settings = await api.updateSettings({
        discord_webhook_url: discordWebhookUrl,
        discord_notify_on: discordNotifyOn,
        discord_bot_username: discordBotUsername,
        discord_bot_avatar_url: discordBotAvatarUrl,
        discord_mention_role_id: discordMentionRoleId,
        discord_mention_on: discordMentionOn,
      })
      settleSave('discord', sent)
      showToast('Discord settings saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      discordSaving = false
    }
  }

  async function testDiscord() {
    if (readOnly) return
    if (!discordWebhookUrl) {
      showToast('Enter a webhook URL first', 'error')
      return
    }
    discordTesting = true
    try {
      await api.testDiscordWebhook(discordWebhookUrl)
      showToast('Test notification sent to Discord!', 'success')
    } catch (e) {
      showToast('Discord test failed: ' + e.message, 'error')
    } finally {
      discordTesting = false
    }
  }

  async function saveStagingOverride() {
    if (readOnly) return
    stagingSaving = true
    const sent = sending('staging')
    try {
      stagingInfo = await api.setStagingOverride(stagingOverrideInput)
      const override = stagingInfo?.override || ''
      settleSave('staging', sent, () => { stagingOverrideInput = override })
      showToast(override ? 'Staging path updated' : 'Staging reset to auto', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      stagingSaving = false
    }
  }

  async function resetStagingOverride() {
    if (readOnly) return
    stagingOverrideInput = ''
    stagingSaving = true
    const sent = sending('staging')
    try {
      stagingInfo = await api.setStagingOverride('')
      settleSave('staging', sent)
      showToast('Staging reset to automatic cascade', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      stagingSaving = false
    }
  }

  async function saveSnapshotPath() {
    if (readOnly || snapshotPathSaving || usbBackupSaving) return
    snapshotPathSaving = true
    const sent = sending('database')
    try {
      databaseInfo = await api.setSnapshotPath(snapshotPathInput)
      usbBackupWarning = databaseInfo?.usb_backup_warning || ''
      usbBackupError = ''
      const override = databaseInfo?.snapshot_path_override || ''
      const { text, tone } = snapshotMigrationMessage(
        databaseInfo,
        override ? 'Snapshot path updated' : 'Snapshot path reset to default',
      )
      settleSave('database', sent, () => { snapshotPathInput = override })
      showToast(text, tone)
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      snapshotPathSaving = false
    }
  }

  async function resetSnapshotPath() {
    if (readOnly || snapshotPathSaving || usbBackupSaving) return
    snapshotPathInput = ''
    snapshotPathSaving = true
    const sent = sending('database')
    try {
      databaseInfo = await api.setSnapshotPath('')
      usbBackupWarning = databaseInfo?.usb_backup_warning || ''
      usbBackupError = ''
      const { text, tone } = snapshotMigrationMessage(databaseInfo, 'Snapshot path reset to default')
      settleSave('database', sent)
      showToast(text, tone)
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      snapshotPathSaving = false
    }
  }

  async function toggleUSBBackup(next) {
    if (readOnly || usbBackupSaving || snapshotPathSaving) return
    usbBackupSaving = true
    usbBackupError = ''
    try {
      const updated = await api.setUSBBackupEnabled(next)
      databaseInfo = updated
      if (updated?.usb_backup_warning) {
        usbBackupWarning = updated.usb_backup_warning
        showToast(updated.usb_backup_warning, 'warning')
      } else {
        usbBackupWarning = ''
        showToast(
          updated?.usb_backup_enabled !== false
            ? 'USB flash backup enabled'
            : 'USB flash backup disabled',
          'success',
        )
      }
    } catch (e) {
      usbBackupError = e?.message || 'Failed to update USB flash backup setting'
      showToast(usbBackupError, 'error')
    } finally {
      usbBackupSaving = false
    }
  }

  async function saveAppdataPath() {
    if (readOnly) return
    appdataSaving = true
    const sent = sending('appdata')
    try {
      const res = await api.setAppdataPath(appdataPath)
      appdataDefault = res.default || appdataDefault
      settleSave('appdata', sent, () => { appdataPath = res.path })
      showToast('Appdata path saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      appdataSaving = false
    }
  }

  async function resetAppdataPath() {
    if (readOnly) return
    appdataSaving = true
    const sent = sending('appdata')
    try {
      const res = await api.setAppdataPath('')
      // Reset stores the default, not the path on screen when it was pressed.
      settleSave('appdata', sent, () => { appdataPath = res.path }, snapshot([text(res.path)]))
      showToast('Appdata path reset to default', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      appdataSaving = false
    }
  }

  async function saveHistoryRetention() {
    if (readOnly) return
    historyRetentionSaving = true
    const sent = sending('history')
    try {
      settings = await api.updateSettings({ history_retention_days: historyRetention })
      settleSave('history', sent)
      showToast('History retention saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      historyRetentionSaving = false
    }
  }

  async function saveEncryption() {
    if (encPassphrase !== encConfirm) {
      showToast('Passphrases do not match', 'error')
      return
    }
    if ([...encPassphrase].length < 12) {
      showToast('Passphrase must be at least 12 characters', 'error')
      return
    }
    encSaving = true
    try {
      await api.setEncryption(encPassphrase)
      encryptionEnabled = true
      encPassphrase = ''
      encConfirm = ''
      markSaved('encryption')
      showToast('Encryption passphrase set', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      encSaving = false
    }
  }

  async function removeEncryption() {
    confirmEncRemoval = true
  }

  async function doRemoveEncryption() {
    confirmEncRemoval = false
    encSaving = true
    try {
      await api.setEncryption('')
      encryptionEnabled = false
      revealedPassphrase = ''
      showingPassphrase = false
      changingPassphrase = false
      showToast('Encryption disabled', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      encSaving = false
    }
  }

  async function downloadEmergencyKit() {
    try {
      const res = await api.getEncryptionPassphrase()
      const date = new Date().toISOString().split('T')[0]
      const host = window.location.hostname
      const content = [
        'VAULT EMERGENCY KIT',
        '====================',
        '',
        `Encryption Passphrase: ${res.passphrase}`,
        '',
        `Created: ${date}`,
        `Server:  ${host}`,
        '',
        'IMPORTANT: Keep this file in a safe place.',
        'You will need this passphrase to restore encrypted backups.',
        'If you lose this passphrase, encrypted backups cannot be recovered.',
        '',
        'Deduplicated backups also open with this passphrase once a backup has',
        'run with it set. Keep a copy of vault.key as well (Settings > Security >',
        'Server key): it opens deduplicated backups with no passphrase at all.',
        '',
      ].join('\n')
      const blob = new Blob([content], { type: 'text/plain' })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = `vault-emergency-kit-${date}.txt`
      a.click()
      // Defer revocation: some browsers start the download asynchronously
      // after a.click(), and revoking the URL synchronously can race the
      // download on slow disks.
      setTimeout(() => URL.revokeObjectURL(url), 1000)
      showToast('Emergency kit downloaded', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function saveCompactionThreshold() {
    if (readOnly) return
    compactionSaving = true
    try {
      const str = String(compactionThreshold).trim()
      if (str === '') {
        showToast('Nothing to save', 'info')
        return
      }
      const n = Number.parseInt(str, 10)
      if (!Number.isInteger(n) || n < 0 || n > 100) {
        showToast('Compaction threshold must be an integer between 0 and 100', 'error')
        return
      }
      const value = (n / 100).toFixed(2) // "0.50"
      const sent = sending('dedup')
      settings = await api.updateSettings({ dedup_compaction_min_dead_ratio: value })
      const rawRatio = settings?.dedup_compaction_min_dead_ratio
      settleSave('dedup', sent, () => {
        if (rawRatio === undefined || rawRatio === null || rawRatio === '') return
        const f = Number.parseFloat(rawRatio)
        if (Number.isFinite(f)) compactionThreshold = String(Math.round(f * 100))
      })
      showToast('Compaction threshold saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      compactionSaving = false
    }
  }

  async function saveAutoThrottle() {
    if (readOnly) return
    autoThrottleSaving = true
    try {
      const link = Number.parseInt(String(autoThrottleLink).trim() || '0', 10)
      const floor = Number.parseInt(String(autoThrottleFloor).trim() || '5', 10)
      if (autoThrottleEnabled && (!Number.isInteger(link) || link <= 0)) {
        showToast('Set your link upload capacity in Mbps to enable adaptive throttling', 'error')
        autoThrottleSaving = false
        return
      }
      if (!Number.isInteger(floor) || floor < 0 || (link > 0 && floor > link)) {
        showToast('Minimum rate must be between 0 and the link capacity', 'error')
        autoThrottleSaving = false
        return
      }
      const sent = sending('throttle')
      settings = await api.updateSettings({
        auto_throttle_enabled: autoThrottleEnabled ? 'true' : 'false',
        auto_throttle_link_mbps: String(link),
        auto_throttle_floor_mbps: String(floor),
      })
      settleSave('throttle', sent)
      showToast('Upload throttling saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      autoThrottleSaving = false
    }
  }

  // The setting is stored as a JSON array; the textarea shows one path per
  // line. A malformed stored value degrades to empty rather than throwing,
  // so a hand-edited setting cannot break the whole Settings page.
  function parseExcludeList(raw) {
    if (!raw) return ''
    try {
      const arr = JSON.parse(raw)
      return Array.isArray(arr) ? arr.join('\n') : ''
    } catch {
      return ''
    }
  }

  async function saveExclusions() {
    if (readOnly) return
    exclusionsSaving = true
    try {
      const paths = globalExcludes
        .split('\n')
        .map((p) => p.trim())
        .filter((p) => p !== '')
      const sent = sending('exclusions')
      settings = await api.updateSettings({
        global_exclude_paths: JSON.stringify(paths),
        label_exclusions_enabled: labelExclusionsEnabled ? 'true' : 'false',
      })
      const stored = parseExcludeList(settings?.global_exclude_paths)
      settleSave('exclusions', sent, () => { globalExcludes = stored })
      showToast('Exclusions saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      exclusionsSaving = false
    }
  }

  async function saveRetryPolicy() {
    if (readOnly) return
    retrySaving = true
    try {
      const payload = {}
      const maxStr = String(retryMax).trim()
      // Allow blank to leave it unchanged (the backend keeps the existing
      // value). Coerce to a string because settings are stored as strings.
      if (maxStr !== '') {
        const n = Number.parseInt(maxStr, 10)
        if (!Number.isInteger(n) || n < 0 || n > 10) {
          showToast('Max retries must be between 0 and 10', 'error')
          retrySaving = false
          return
        }
        payload.retry_max_default = String(n)
      }
      const delaysStr = (retryDelays || '').trim()
      if (delaysStr !== '') {
        payload.retry_delays_default = delaysStr
      }
      if (Object.keys(payload).length === 0) {
        showToast('Nothing to save', 'info')
        retrySaving = false
        return
      }
      const sent = sending('retry')
      settings = await api.updateSettings(payload)
      settleSave('retry', sent, () => {
        retryMax = settings?.retry_max_default ?? retryMax
        retryDelays = settings?.retry_delays_default ?? retryDelays
      })
      showToast('Retry policy saved', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      retrySaving = false
    }
  }

  let serverKeyDownloading = $state(false)

  async function downloadServerKey() {
    serverKeyDownloading = true
    try {
      const blob = await api.downloadServerKey()
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = 'vault.key'
      a.click()
      // Deferred for the same reason as the emergency kit.
      setTimeout(() => URL.revokeObjectURL(url), 1000)
      showToast('vault.key downloaded — store it somewhere other than this server', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      serverKeyDownloading = false
    }
  }

  async function refreshRuntime() {
    runtimeLoading = true
    try {
      runtimeInfo = await api.getRuntime()
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      runtimeLoading = false
    }
  }

  async function saveMemoryLimit() {
    if (readOnly) return
    // An emptied number input binds as null, not ''.
    const raw = memoryLimitMb == null ? '' : String(memoryLimitMb).trim()
    if (raw === '') {
      showToast('Nothing to save', 'info')
      return
    }
    const n = Number(raw)
    if (!Number.isInteger(n) || (n !== 0 && (n < 512 || n > 1048576))) {
      showToast('Memory limit must be 0 (off) or 512–1048576 MiB', 'error')
      return
    }
    memoryLimitSaving = true
    const sent = sending('memory')
    try {
      settings = await api.updateSettings({ memory_limit_mb: String(n) })
      settleSave('memory', sent, () => { memoryLimitMb = settings?.memory_limit_mb ?? String(n) })
      showToast(n === 0 ? 'Memory limit turned off' : 'Memory limit saved', 'success')
      await refreshRuntime()
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      memoryLimitSaving = false
    }
  }

  function formatLimitSource(src) {
    if (src === 'environment') return 'GOMEMLIMIT environment variable'
    if (src === 'setting') return 'this setting'
    return 'off'
  }

  async function downloadDiagnostics() {
    diagnosticsDownloading = true
    try {
      const blob = await api.downloadDiagnostics()
      const date = new Date().toISOString().split('T')[0]
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = `vault-diagnostics-${date}.zip`
      a.click()
      URL.revokeObjectURL(url)
      showToast('Diagnostics bundle downloaded', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      diagnosticsDownloading = false
    }
  }

  async function toggleShowPassphrase() {
    if (showingPassphrase) {
      showingPassphrase = false
      revealedPassphrase = ''
      return
    }
    loadingPassphrase = true
    try {
      const res = await api.getEncryptionPassphrase()
      revealedPassphrase = res.passphrase
      showingPassphrase = true
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      loadingPassphrase = false
    }
  }

  function startChangePassphrase() {
    changingPassphrase = true
    changeNewPass = ''
    changeConfirmPass = ''
  }

  function cancelChangePassphrase() {
    changingPassphrase = false
    changeNewPass = ''
    changeConfirmPass = ''
  }

  async function saveChangePassphrase() {
    if (changeNewPass !== changeConfirmPass) {
      showToast('Passphrases do not match', 'error')
      return
    }
    if ([...changeNewPass].length < 12) {
      showToast('Passphrase must be at least 12 characters', 'error')
      return
    }
    encSaving = true
    try {
      await api.setEncryption(changeNewPass)
      changingPassphrase = false
      changeNewPass = ''
      changeConfirmPass = ''
      revealedPassphrase = ''
      showingPassphrase = false
      showToast('Encryption passphrase changed. Existing backups still require the old passphrase.', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      encSaving = false
    }
  }

  async function generateApiKey() {
    apiKeyGenerating = true
    try {
      const res = await api.generateAPIKey()
      apiKeyEnabled = true
      apiKeyRevealed = res.api_key
      apiKeyShowing = true
      showToast('API key generated – copy it now', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      apiKeyGenerating = false
    }
  }

  async function toggleApiKeyReveal() {
    if (apiKeyShowing) {
      apiKeyShowing = false
      apiKeyRevealed = ''
      return
    }
    apiKeyLoading = true
    try {
      const res = await api.revealAPIKey()
      apiKeyRevealed = res.api_key
      apiKeyShowing = true
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      apiKeyLoading = false
    }
  }

  async function rotateApiKey() {
    apiKeyGenerating = true
    try {
      const res = await api.rotateAPIKey()
      apiKeyRevealed = res.api_key
      apiKeyShowing = true
      showToast('API key rotated – copy the new key', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      apiKeyGenerating = false
    }
  }

  async function revokeApiKey() {
    confirmApiKeyRevoke = false
    apiKeyRevoking = true
    try {
      await api.revokeAPIKey()
      apiKeyEnabled = false
      apiKeyRevealed = ''
      apiKeyShowing = false
      showToast('API key revoked – remote access disabled', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      apiKeyRevoking = false
    }
  }

  async function copyApiKey() {
    if (apiKeyRevealed) {
      if (await copyText(apiKeyRevealed)) {
        showToast('API key copied to clipboard', 'success')
      } else {
        showToast('Failed to copy – clipboard access denied', 'error')
      }
    }
  }

  let notificationsOn = $derived(settings.notifications_enabled !== 'false')
  let backupRuleOn = $derived(settings.backup_rule_enabled !== 'false')
  let containerBackupOn = $derived(settings.container_backup_enabled !== 'false')
  let vmBackupOn = $derived(settings.vm_backup_enabled !== 'false')
  let folderBackupOn = $derived(settings.folder_backup_enabled !== 'false')
  let flashBackupOn = $derived(settings.flash_backup_enabled !== 'false')

  // Anomaly detection settings state (Task 19)
  let anomalyEnabled = $state(true)
  let anomalySensitivityDefault = $state('balanced')
  let anomalyNotifyMinSeverity = $state('critical')

  // Every section with its own Save or Apply remembers what was last loaded
  // or saved, so a pending edit shows as unsaved and leaving the page by any
  // route (links, the command palette, Back/Forward, closing the tab) asks
  // first (#687, #719). Switching Settings tabs keeps the edits, so it never
  // asks. Switches and selects that save as soon as they change aren't here.
  const text = (v) => String(v ?? '')
  const sections = {
    // RetryDelaysEditor fills an empty value with one 15-minute row when it
    // first shows, which isn't an edit.
    retry: { label: 'Retry Policy', value: () => [text(retryMax), text(retryDelays).trim() || JSON.stringify([15 * 60])] },
    throttle: { label: 'Upload Throttling', value: () => [autoThrottleEnabled, text(autoThrottleLink), text(autoThrottleFloor)] },
    exclusions: { label: 'Backup Exclusions', value: () => [globalExcludes, labelExclusionsEnabled] },
    dedup: { label: 'Dedup', value: () => [text(compactionThreshold)] },
    anomaly: { label: 'Anomaly Detection', value: () => [anomalyEnabled, anomalySensitivityDefault, anomalyNotifyMinSeverity] },
    appdata: { label: 'Appdata Path', value: () => [text(appdataPath)] },
    staging: { label: 'Staging', value: () => [text(stagingOverrideInput)] },
    history: { label: 'History Retention', value: () => [text(historyRetention)] },
    database: { label: 'Database', value: () => [text(snapshotPathInput)] },
    memory: { label: 'Memory', value: () => [text(memoryLimitMb)] },
    discord: {
      label: 'Discord',
      value: () => [discordWebhookUrl, discordNotifyOn, discordBotUsername, discordBotAvatarUrl, discordMentionRoleId, discordMentionOn],
    },
    // Passphrase fields start empty and are cleared once saved or cancelled.
    encryption: {
      label: 'Encryption',
      value: () => [encPassphrase, encConfirm, changingPassphrase ? changeNewPass : '', changingPassphrase ? changeConfirmPass : ''],
    },
  }
  /** @type {Record<string, string>} */
  let saved = $state({})
  /** Take the current values of these sections as their saved baseline. */
  function markSaved(...keys) {
    for (const k of keys) saved[k] = snapshot(sections[k].value())
  }
  /** A section's values as a save is about to send them. */
  function sending(key) {
    return snapshot(sections[key].value())
  }
  /**
   * Records a save that succeeded. If the section is unchanged since the
   * request went out, apply the server's normalised values and take them as
   * the baseline. Otherwise keep the newer edits, unsaved against what the
   * server received (#718).
   */
  function settleSave(key, sent, apply = () => {}, stored = sent) {
    if (snapshot(sections[key].value()) !== sent) {
      // Edited while saving: keep the newer text, against what the server holds.
      saved[key] = stored
      return
    }
    apply()
    markSaved(key)
  }
  /** @type {Record<string, boolean>} */
  let dirty = $derived(Object.fromEntries(
    Object.keys(sections).map((k) => [k, saved[k] != null && snapshot(sections[k].value()) !== saved[k]]),
  ))
  let unsavedSections = $derived(readOnly ? [] : Object.keys(sections).filter((k) => dirty[k]).map((k) => sections[k].label))
  let anyUnsaved = $derived(unsavedSections.length > 0)

  // Answers the router's leave guard while "Discard changes?" is open.
  /** @type {((leave: boolean) => void) | null} */
  let answerLeave = $state(null)
  function confirmLeave() {
    if (!anyUnsaved) return true
    return new Promise((resolve) => {
      answerLeave = (leave) => {
        answerLeave = null
        resolve(leave)
      }
    })
  }
  let anomalySaving = $state(false)

  // Replication enable/disable (feature visibility)
  let replicationEnabledSetting = $state(true)
  let replicationSaving = $state(false)

  // Storage verbose logging (Task 12 – storage resilience)
  let storageVerboseLogging = $state(false)
  let storageVerboseSaving = $state(false)

  // Log level (Issue #346)
  let logLevel = $state('info')
  let logLevelSaving = $state(false)

  async function saveLogLevel() {
    if (readOnly || logLevelSaving) return
    logLevelSaving = true
    try {
      settings = await api.updateSettings({
        log_level: logLevel,
      })
      showToast('Log level updated', 'success')
    } catch (e) {
      try {
        settings = await api.getSettings()
        logLevel = settings?.log_level || 'info'
      } catch {
        // preserve current value
      }
      showToast(e.message, 'error')
    } finally {
      logLevelSaving = false
    }
  }

  async function saveAnomalySettings() {
    if (readOnly) return
    anomalySaving = true
    const sent = sending('anomaly')
    const enabled = anomalyEnabled
    try {
      settings = await api.updateSettings({
        anomaly_detection_enabled: enabled ? 'true' : 'false',
        anomaly_sensitivity_default: anomalySensitivityDefault,
        anomaly_notify_min_severity: anomalyNotifyMinSeverity,
      })
      settleSave('anomaly', sent)
      showToast('Anomaly detection settings saved', 'success')
      setAnomalyEnabled(enabled)
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      anomalySaving = false
    }
  }

  // Both toggles save immediately on flip (no separate Save button); on
  // failure the switch rolls back so the UI never lies about server state.
  async function toggleReplicationEnabled() {
    if (replicationSaving || readOnly) return
    replicationEnabledSetting = !replicationEnabledSetting
    replicationSaving = true
    try {
      settings = await api.updateSettings({
        replication_enabled: replicationEnabledSetting ? 'true' : 'false',
      })
      setReplicationEnabled(replicationEnabledSetting)
      showToast(replicationEnabledSetting ? 'Replication enabled' : 'Replication disabled', 'success')
    } catch (e) {
      // The PUT may have persisted even though the response was lost —
      // reconcile from the server rather than blindly inverting, so the
      // switch never disagrees with actual daemon state.
      try {
        settings = await api.getSettings()
        replicationEnabledSetting = settings?.replication_enabled === 'true'
        setReplicationEnabled(replicationEnabledSetting)
      } catch {
        replicationEnabledSetting = !replicationEnabledSetting
      }
      showToast(e.message, 'error')
    } finally {
      replicationSaving = false
    }
  }

  async function toggleStorageVerboseLogging() {
    if (readOnly || storageVerboseSaving) return
    storageVerboseLogging = !storageVerboseLogging
    storageVerboseSaving = true
    try {
      settings = await api.updateSettings({
        storage_verbose_logging: storageVerboseLogging ? 'true' : 'false',
      })
      showToast(storageVerboseLogging ? 'Verbose storage logging enabled' : 'Verbose storage logging disabled', 'success')
    } catch (e) {
      try {
        settings = await api.getSettings()
        storageVerboseLogging = settings?.storage_verbose_logging === 'true'
      } catch {
        storageVerboseLogging = !storageVerboseLogging
      }
      showToast(e.message, 'error')
    } finally {
      storageVerboseSaving = false
    }
  }

  $effect(() => {
    const stopUnload = guardUnload(() => anyUnsaved)
    const stopLeave = onBeforeLeave(confirmLeave)
    return () => { stopUnload(); stopLeave() }
  })
</script>

{#snippet unsavedNote(dirty, key, extra = '')}
  <span id="unsaved-{key}" role="status" class="text-xs font-medium text-warning flex items-center gap-1.5 {dirty ? extra : ''}">
    {#if dirty}
      <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/></svg>
      Unsaved changes
    {/if}
  </span>
{/snippet}

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <div class="mb-6">
    <h1 class="text-2xl font-bold text-text">Settings</h1>
    <p class="text-sm text-text-muted mt-1">Server information and preferences</p>
  </div>

  {#if loading}
    <Spinner text="Loading settings..." />
  {:else}
    {#if isReplicaMode()}
      <div class="flex items-center gap-2.5 bg-surface-3 border border-border rounded-xl px-4 py-2.5 mb-4 text-sm text-text-muted">
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
        <span>Read-only replica — secret and destructive actions are disabled on this instance.</span>
      </div>
    {/if}

    <!-- Tab Navigation -->
    <div role="tablist" aria-label="Settings sections" class="flex gap-1 border-b border-border mb-6 overflow-x-auto">
      {#each tabs as tab (tab.id)}
        <button
          type="button"
          role="tab"
          id="settings-tab-{tab.id}"
          aria-selected={activeTab === tab.id}
          aria-controls={activeTab === tab.id ? `settings-panel-${tab.id}` : undefined}
          tabindex={activeTab === tab.id ? 0 : -1}
          onclick={() => selectTab(tab.id)}
          onkeydown={onTabKeydown}
          class="px-4 py-2 text-sm font-medium border-b-2 transition-colors whitespace-nowrap {activeTab === tab.id ? 'border-vault text-vault-text' : 'border-transparent text-text-muted hover:text-text'}"
        >
          {tab.label}
        </button>
      {/each}
    </div>

    <div role="tabpanel" id="settings-panel-{activeTab}" aria-labelledby="settings-tab-{activeTab}" tabindex="0" class="settings-panel space-y-6" style="--sticky-offset: {activeTab === 'general' ? stickyHeight + 12 : 0}px">
      <!-- === GENERAL TAB === -->
      {#if activeTab === 'general'}
      <!-- Jump-to bar (#208 / E11) — sticky so long-tab settings stay reachable -->
      <div use:measureHeight class="sticky top-0 z-10 -mx-1 px-1 py-2 bg-surface/95 backdrop-blur border-b border-border flex flex-wrap items-center gap-2">
        <span class="text-2xs font-semibold uppercase tracking-wide text-text-muted shrink-0">Jump to</span>
        {#each generalSections.filter(s => s.id !== 'set-database' || databaseInfo) as sec (sec.id)}
          <button type="button" onclick={() => jumpToSetting(sec.id)}
            class="px-2.5 py-1 text-xs font-medium rounded-full border border-border bg-surface-3 text-text-muted hover:border-vault/40 hover:text-text transition-colors whitespace-nowrap shrink-0">
            {sec.label}
          </button>
        {/each}
      </div>

      <!-- Appearance / Theme -->
      <div id="set-appearance" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Appearance</h2>
        </div>
        <div class="px-5 py-4 space-y-4">
          <!-- Theme Style -->
          <div>
            <p id="theme-style-label" class="text-sm text-text-muted mb-2">Theme style</p>
            <div role="group" aria-labelledby="theme-style-label" class="grid grid-cols-2 sm:grid-cols-3 gap-1 bg-surface-3 rounded-lg p-1 max-w-md">
              {#each [
                { value: 'default', label: 'Default', icon: 'M7 21a4 4 0 01-4-4V5a2 2 0 012-2h4a2 2 0 012 2v12a4 4 0 01-4 4zm0 0h12a2 2 0 002-2v-4a2 2 0 00-2-2h-2.343M11 7.343l1.657-1.657a2 2 0 012.828 0l2.829 2.829a2 2 0 010 2.828l-8.486 8.485M7 17h.01' },
                { value: '1bit', label: '1-Bit', icon: 'M8 9l4-4 4 4m0 6l-4 4-4-4' },
                { value: 'retro', label: 'Retro', icon: 'M14 10l-2 1m0 0l-2-1m2 1v2.5M20 7l-2 1m2-1l-2-1m2 1v2.5M14 4l-2-1-2 1M4 7l2-1M4 7l2 1M4 7v2.5M12 21l-2-1m2 1l2-1m-2 1v-2.5M6 18l-2-1v-2.5M18 18l2-1v-2.5' },
                { value: 'dracula', label: 'Dracula', icon: 'M5 3v4M3 5h4M6 17v4m-2-2h4m5-16l2.286 6.857L21 12l-5.714 2.143L13 21l-2.286-6.857L5 12l5.714-2.143L13 3z' },
                { value: 'catppuccin', label: 'Catppuccin', icon: 'M4.318 6.318a4.5 4.5 0 000 6.364L12 20.364l7.682-7.682a4.5 4.5 0 00-6.364-6.364L12 7.636l-1.318-1.318a4.5 4.5 0 00-6.364 0z' },
              ] as opt (opt.value)}
                <button
                  type="button"
                  onclick={() => setStyle(/** @type {'default'|'1bit'|'retro'|'dracula'|'catppuccin'} */ (opt.value))}
                  aria-pressed={getStyle() === opt.value}
                  class="flex items-center justify-center gap-1.5 px-3 py-2 text-sm rounded-md transition-all {getStyle() === opt.value ? 'bg-vault text-on-vault font-medium shadow-sm' : 'text-text-muted hover:text-text'}"
                >
                  <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={opt.icon}/></svg>
                  {opt.label}
                </button>
              {/each}
            </div>
          </div>

          <!-- Color Mode -->
          <div>
            <p id="color-mode-label" class="text-sm text-text-muted mb-2">Color mode</p>
            <div role="group" aria-labelledby="color-mode-label" aria-describedby={getIsModeLocked() ? 'color-mode-locked' : undefined} class="grid grid-cols-3 gap-1 bg-surface-3 rounded-lg p-1 max-w-xs">
              {#each [
                { value: 'light', label: 'Light', icon: 'M12 3v1m0 16v1m9-9h-1M4 12H3m15.364 6.364l-.707-.707M6.343 6.343l-.707-.707m12.728 0l-.707.707M6.343 17.657l-.707.707M16 12a4 4 0 11-8 0 4 4 0 018 0z' },
                { value: 'system', label: 'System', icon: ITEM_TYPE_ICONS.vm },
                { value: 'dark', label: 'Dark', icon: 'M20.354 15.354A9 9 0 018.646 3.646 9.003 9.003 0 0012 21a9.003 9.003 0 008.354-5.646z' },
              ] as opt (opt.value)}
                <button
                  type="button"
                  onclick={() => setMode(/** @type {'light'|'system'|'dark'} */ (opt.value))}
                  disabled={getIsModeLocked()}
                  aria-pressed={getMode() === opt.value}
                  class="flex items-center justify-center gap-1.5 px-3 py-2 text-sm rounded-md transition-all disabled:opacity-50 disabled:cursor-not-allowed {getMode() === opt.value ? 'bg-vault text-on-vault font-medium shadow-sm' : 'text-text-muted enabled:hover:text-text'}"
                >
                  <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={opt.icon}/></svg>
                  {opt.label}
                </button>
              {/each}
            </div>
            {#if getIsModeLocked()}
              <p id="color-mode-locked" class="text-xs text-text-muted mt-2">Dracula is always dark. Your saved mode comes back when you choose another style.</p>
            {/if}
          </div>
        </div>
      </div>

      <!-- Backup Targets -->
      <div id="set-targets" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Backup Targets</h2>
          <p class="text-xs text-text-muted mt-0.5">Select what Vault should monitor. Disabled items won't show as unprotected on Dashboard or Recovery.</p>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Containers</p>
              <p class="text-xs text-text-muted mt-0.5">Docker containers on this server</p>
            </div>
            <Switch
              size="md"
              checked={containerBackupOn}
              onchange={() => toggleBackupTarget('container_backup_enabled')}
              disabled={saving || readOnly}
              label="Toggle container backup tracking"
            />
          </div>
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Virtual Machines</p>
              <p class="text-xs text-text-muted mt-0.5">Libvirt VMs on this server</p>
            </div>
            <Switch
              size="md"
              checked={vmBackupOn}
              onchange={() => toggleBackupTarget('vm_backup_enabled')}
              disabled={saving || readOnly}
              label="Toggle VM backup tracking"
            />
          </div>
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Folders & Files</p>
              <p class="text-xs text-text-muted mt-0.5">Custom folder and file path backups</p>
            </div>
            <Switch
              size="md"
              checked={folderBackupOn}
              onchange={() => toggleBackupTarget('folder_backup_enabled')}
              disabled={saving || readOnly}
              label="Toggle folder backup tracking"
            />
          </div>
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Flash Drive</p>
              <p class="text-xs text-text-muted mt-0.5">Unraid USB boot drive backup</p>
            </div>
            <Switch
              size="md"
              checked={flashBackupOn}
              onchange={() => toggleBackupTarget('flash_backup_enabled')}
              disabled={saving || readOnly}
              label="Toggle flash drive backup tracking"
            />
          </div>
        </div>
      </div>

      <!-- Dashboard -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Dashboard</h2>
          <p class="text-xs text-text-muted mt-0.5">Control which optional panels appear on the Dashboard.</p>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">3-2-1 Backup Rule</p>
              <p class="text-xs text-text-muted mt-0.5">Show the 3-2-1 best-practice compliance panel. Hide it if you run an intentionally simple setup.</p>
            </div>
            <Switch
              size="md"
              checked={backupRuleOn}
              onchange={() => toggleBackupRule()}
              disabled={saving || readOnly}
              label="Toggle 3-2-1 Backup Rule panel"
            />
          </div>
        </div>
      </div>

      <!-- Retry policy -->
      <div id="set-retry" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-retry-policy-heading"><span id="settings-retry-policy-heading">Retry Policy</span> <Tooltip label="Retry Policy" text="Failed runs are retried in the background with the delays below before being marked permanently failed. Individual jobs can override these defaults." /></h2>
          <p class="text-xs text-text-muted mt-0.5">How failed runs are retried before being marked permanently failed.</p>
        </div>
        <div class="p-5 space-y-4">
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <div class="block text-sm font-medium text-text-muted mb-1.5">
                <label for="retry-max">Max retries</label>
                <Tooltip label="Max retries" text="Maximum number of retry attempts after the initial failure. 0 disables retries entirely. Range: 0–10." />
              </div>
              <input
                id="retry-max"
                type="number"
                min="0"
                max="10"
                bind:value={retryMax}
                disabled={readOnly}
                placeholder="2"
                class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted max-lg:min-h-11"
              />
            </div>
            <div>
              <div class="flex items-center mb-1.5">
                <span class="block text-sm font-medium text-text-muted">Delays between retries</span>
                <Tooltip label="Delays between retries" text='How long to wait before each retry. The Nth retry waits for the Nth delay before running. Defaults to 15 min, 1 h, 4 h.' />
              </div>
              <div class:pointer-events-none={readOnly}>
                <RetryDelaysEditor bind:value={retryDelays} />
              </div>
            </div>
          </div>
          {#if !readOnly}
          <div class="flex flex-wrap items-center justify-end gap-3">
            {@render unsavedNote(dirty.retry, 'retry')}
            <button
              onclick={saveRetryPolicy}
              disabled={retrySaving}
              aria-describedby={dirty.retry ? 'unsaved-retry' : undefined}
              class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2"
            >
              {#if retrySaving}<InlineSpinner />{/if}
              Save Retry Policy
            </button>
          </div>
          {/if}
        </div>
      </div>

      <!-- Adaptive Upload Throttling (issue #237) -->
      <div id="set-throttle" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-upload-throttling-heading"><span id="settings-upload-throttling-heading">Upload Throttling</span> <Tooltip label="Upload Throttling" text="When enabled, Vault continuously measures non-Vault traffic on the network link and slows its own uploads so streaming services like Plex or Jellyfin keep their bandwidth. Vault speeds back up when the link goes quiet." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Automatically yield upload bandwidth to other services using your internet link.</p>
        </div>
        <div class="p-5 space-y-4">
          <div class="flex items-center justify-between">
            <p class="text-sm font-medium text-text">Adaptively throttle uploads when the link is busy</p>
            <Switch
              size="md"
              checked={autoThrottleEnabled}
              onchange={() => { if (!readOnly) autoThrottleEnabled = !autoThrottleEnabled }}
              disabled={readOnly}
              label="Toggle adaptive upload throttling"
            />
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <div class="block text-sm font-medium text-text-muted mb-1.5">
                <label for="throttle-link">Link upload capacity (Mbps)</label>
                <Tooltip label="Link upload capacity (Mbps)" text="Your internet connection's upstream speed as quoted by your ISP, in megabits per second. Vault targets this minus current non-Vault traffic minus 10% headroom." />
              </div>
              <input id="throttle-link" type="number" min="1" bind:value={autoThrottleLink} disabled={readOnly}
                placeholder="e.g. 40"
                class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted max-lg:min-h-11" />
            </div>
            <div>
              <div class="block text-sm font-medium text-text-muted mb-1.5">
                <label for="throttle-floor">Minimum Vault rate (Mbps)</label>
                <Tooltip label="Minimum Vault rate (Mbps)" text="Vault never throttles below this rate, so backups always keep progressing even while the link is busy." />
              </div>
              <input id="throttle-floor" type="number" min="0" bind:value={autoThrottleFloor} disabled={readOnly}
                placeholder="5"
                class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted max-lg:min-h-11" />
            </div>
          </div>
          <p class="text-xs text-text-dim">Applies to uploads to network destinations (SFTP, SMB, NFS, WebDAV, S3). Per-destination bandwidth caps still apply — the stricter limit wins. Takes effect within a few seconds of saving, no restart needed.</p>
          {#if !readOnly}
          <div class="flex flex-wrap items-center justify-end gap-3">
            {@render unsavedNote(dirty.throttle, 'throttle')}
            <button onclick={saveAutoThrottle} disabled={autoThrottleSaving} aria-describedby={dirty.throttle ? 'unsaved-throttle' : undefined}
              class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
              {#if autoThrottleSaving}<InlineSpinner />{/if}
              Save Upload Throttling
            </button>
          </div>
          {/if}
        </div>
      </div>

      <!-- Backup Exclusions (issues #257, #258) -->
      <div id="set-exclusions" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-backup-exclusions-heading"><span id="settings-backup-exclusions-heading">Backup Exclusions</span> <Tooltip label="Backup Exclusions" text="Paths listed here are skipped by every folder and container backup, so you don't have to repeat them on each job. They are added to whatever a job already excludes rather than replacing it." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Skip the same paths everywhere, without editing every job.</p>
        </div>
        <div class="p-5 space-y-4">
          <div>
            <div class="block text-sm font-medium text-text-muted mb-1.5">
              <label for="global-excludes">Always exclude these paths</label>
              <Tooltip label="Always exclude these paths" text="One path per line. Matched the same way as a job's own exclusions, so the same patterns work here." />
            </div>
            <textarea id="global-excludes" rows="5" bind:value={globalExcludes} disabled={readOnly}
              placeholder={excludePlaceholder}
              class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted font-mono max-lg:min-h-11"></textarea>
            <p class="text-xs text-text-dim mt-1.5">One path per line. Added to each job's own exclusions — a job can still exclude more.</p>
          </div>
          <div class="flex items-center justify-between pt-1">
            <div class="pr-4">
              <p class="text-sm font-medium text-text">Honour the <code class="font-mono text-xs">vault.exclude</code> label on containers</p>
              <p class="text-xs text-text-dim mt-0.5">A container can declare its own exclusions, e.g. <code class="font-mono">vault.exclude=/config/cache,/tmp</code>. The exclusions travel with the container, so a template or compose file carries its own answer.</p>
            </div>
            <Switch
              size="md"
              checked={labelExclusionsEnabled}
              onchange={() => { if (!readOnly) labelExclusionsEnabled = !labelExclusionsEnabled }}
              disabled={readOnly}
              label="Toggle Docker label exclusions"
            />
          </div>
          {#if !readOnly}
          <div class="flex flex-wrap items-center justify-end gap-3">
            {@render unsavedNote(dirty.exclusions, 'exclusions')}
            <button onclick={saveExclusions} disabled={exclusionsSaving} aria-describedby={dirty.exclusions ? 'unsaved-exclusions' : undefined}
              class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
              {#if exclusionsSaving}<InlineSpinner />{/if}
              Save Exclusions
            </button>
          </div>
          {/if}
        </div>
      </div>

      <!-- Dedup Compaction Threshold -->
      <div id="set-dedup" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-dedup-compaction-heading"><span id="settings-dedup-compaction-heading">Dedup Compaction</span> <Tooltip label="Dedup Compaction" text="With deduplication on, deleting backups leaves gaps inside storage files. 'Run cleanup' rewrites a file once this % of it is wasted space, reclaiming it. Recommended: 50. Lower reclaims sooner (more rewriting); 100 never compacts." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Threshold for repacking partially-dead dedup packs during cleanup.</p>
        </div>
        <div class="p-5 space-y-4">
          <div class="space-y-1">
            <label for="compaction-threshold" class="block text-sm font-medium text-text-muted">
              Compaction threshold (% dead bytes)
            </label>
            <p class="text-xs text-text-muted">
              "Run cleanup" repacks a mixed dedup pack when its dead bytes ≥ this percentage of its size.
              100 disables compaction; smaller values compact more aggressively. Applies to every dedup destination.
            </p>
            <div class="flex items-center gap-2 mt-2">
              <input
                id="compaction-threshold"
                type="number"
                min="0"
                max="100"
                step="1"
                bind:value={compactionThreshold}
                disabled={readOnly}
                placeholder="50"
                class="w-24 px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted max-lg:min-h-11"
              />
              <span class="text-sm text-text-muted">%</span>
              {#if !readOnly}
              <button
                type="button"
                onclick={saveCompactionThreshold}
                disabled={compactionSaving}
                aria-describedby={dirty.dedup ? 'unsaved-dedup' : undefined}
                class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2"
              >
                {#if compactionSaving}<InlineSpinner />{/if}
                {compactionSaving ? 'Saving…' : 'Save'}
              </button>
              {@render unsavedNote(dirty.dedup, 'dedup')}
              {/if}
            </div>
          </div>
        </div>
      </div>

      <!-- Anomaly Detection -->
      <div id="set-anomaly" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-anomaly-detection-heading"><span id="settings-anomaly-detection-heading">Anomaly Detection</span> <Tooltip label="Anomaly Detection" text="Vault monitors backup size, duration, and reliability for statistical anomalies. Anomalies are surfaced in the Anomalies page and optionally sent as notifications." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Automatically detect unusual patterns in backup behaviour.</p>
        </div>
        <div class="divide-y divide-border">
          <!-- Enabled toggle -->
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Anomaly detection enabled</p>
              <p class="text-xs text-text-muted mt-0.5">Evaluate each completed backup run for statistical anomalies.</p>
            </div>
            <Switch
              size="md"
              checked={anomalyEnabled}
              onchange={() => anomalyEnabled = !anomalyEnabled}
              disabled={readOnly}
              label="Toggle anomaly detection"
            />
          </div>
          <!-- Default sensitivity -->
          <div class="px-5 py-4">
            <div class="block text-sm font-medium text-text mb-1.5">
              <label for="anomaly-sensitivity">Default sensitivity</label>
              <Tooltip label="Default sensitivity" text="Controls how aggressively anomalies are raised. Strict raises anomalies at small deviations (more alerts). Permissive only raises anomalies at large deviations (fewer alerts). Individual jobs can override this." />
            </div>
            <select
              id="anomaly-sensitivity"
              bind:value={anomalySensitivityDefault}
              disabled={readOnly}
              class="w-full max-w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
            >
              <option value="strict">Strict – flag small deviations</option>
              <option value="balanced">Balanced – moderate threshold (recommended)</option>
              <option value="permissive">Permissive – flag large deviations only</option>
            </select>
          </div>
          <!-- Notify minimum severity -->
          <div class="px-5 py-4">
            <div class="block text-sm font-medium text-text mb-1.5">
              <label for="anomaly-notify-severity">Notify minimum severity</label>
              <Tooltip label="Notify minimum severity" text="Only send notifications for anomalies at or above this severity level. Lower severities are still recorded but won't trigger a notification." />
            </div>
            <select
              id="anomaly-notify-severity"
              bind:value={anomalyNotifyMinSeverity}
              disabled={readOnly}
              class="w-full max-w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
            >
              <option value="info">Info – notify on all anomalies</option>
              <option value="warning">Warning – skip informational</option>
              <option value="critical">Critical – only urgent anomalies</option>
            </select>
          </div>
          <!-- Save button -->
          {#if !readOnly}
          <div class="px-5 py-3 flex flex-wrap items-center justify-end gap-3">
            {@render unsavedNote(dirty.anomaly, 'anomaly')}
            <button
              onclick={saveAnomalySettings}
              disabled={anomalySaving}
              aria-describedby={dirty.anomaly ? 'unsaved-anomaly' : undefined}
              class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2"
            >
              {#if anomalySaving}
                <InlineSpinner />
              {/if}
              Save Anomaly Settings
            </button>
          </div>
          {/if}
        </div>
      </div>

      <!-- Replication -->
      {#if health?.mode !== 'replica'}
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-replication-heading"><span id="settings-replication-heading">Replication</span> <Tooltip label="Replication" text="Replication mirrors backups to other Vault instances. Disable to hide the Replication page and pause all scheduled replication syncs." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Show the Replication page and run scheduled replication syncs.</p>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Replication enabled</p>
              <p class="text-xs text-text-muted mt-0.5">When off, Replication is hidden from the sidebar and scheduled syncs are paused.</p>
            </div>
            <Switch
              size="md"
              checked={replicationEnabledSetting}
              onchange={() => toggleReplicationEnabled()}
              disabled={replicationSaving || readOnly}
              label="Toggle replication"
            />
          </div>
        </div>
      </div>
      {/if}

      <!-- Storage & Daemon Logging -->
      <div id="set-logging" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-logging-heading"><span id="settings-logging-heading">Logging</span> <Tooltip label="Logging" text="Configure log output verbosity for the Vault daemon and storage adapters." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Control daemon log levels and verbose storage tracing.</p>
        </div>
        <div class="divide-y divide-border">
          <!-- Log level (Issue #346) -->
          <div class="px-5 py-4">
            <div class="block text-sm font-medium text-text mb-1.5">
              <label for="log-level">Log level</label>
              <Tooltip label="Log level" text="Minimum log level emitted by the daemon. Debug includes fine-grained diagnostics; Info is the standard operational level; Warn and Error restrict output to unexpected conditions and failures." />
            </div>
            <div class="flex items-center gap-2">
              <select
                id="log-level"
                bind:value={logLevel}
                onchange={saveLogLevel}
                disabled={readOnly || logLevelSaving}
                class="w-full max-w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text disabled:opacity-60 cursor-pointer max-lg:min-h-11"
              >
                <option value="debug">Debug</option>
                <option value="info">Informational</option>
                <option value="warn">Warning</option>
                <option value="error">Errors</option>
              </select>
              {#if logLevelSaving}
                <InlineSpinner />
              {/if}
            </div>
          </div>
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Verbose storage logging</p>
              <p class="text-xs text-text-muted mt-0.5">Per-operation trace in the daemon log; off by default.</p>
            </div>
            <Switch
              size="md"
              checked={storageVerboseLogging}
              onchange={() => toggleStorageVerboseLogging()}
              disabled={readOnly || storageVerboseSaving}
              label="Toggle verbose storage logging"
            />
          </div>
        </div>
      </div>

      {/if}

      <!-- === NOTIFICATIONS TAB === -->
      {#if activeTab === 'notifications'}
      <!-- Notifications -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Notifications</h2>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-4 flex items-center justify-between">
            <div>
              <p class="text-sm font-medium text-text">Unraid Notifications</p>
              <p class="text-xs text-text-muted mt-0.5">Send alerts to the Unraid notification system when backups fail, partially complete, or succeed (based on each job's "Notify On" setting).</p>
            </div>
            <Switch
              size="md"
              checked={notificationsOn}
              onchange={() => toggleNotifications()}
              disabled={saving || readOnly}
              label="Toggle notifications"
            />
          </div>
          <div class="px-5 py-3">
            <p class="text-xs text-text-dim">
              Discord backup alerts have their own Notify On control. A job set to Never mutes its backup alerts on both channels.
            </p>
          </div>
        </div>
      </div>

      <!-- Discord Notifications -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Discord Notifications</h2>
          <p class="text-xs text-text-muted mt-0.5">Get backup status alerts sent to a Discord channel via webhook.</p>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-4">
            <label for="discord-url" class="block text-sm font-medium text-text mb-1.5">Webhook URL</label>
            <div class="flex gap-2">
              <input
                id="discord-url"
                type="url"
                bind:value={discordWebhookUrl}
                disabled={readOnly}
                placeholder="https://discord.com/api/webhooks/..."
                class="flex-1 text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted max-lg:min-h-11"
              />
              <button
                onclick={testDiscord}
                disabled={discordTesting || !discordWebhookUrl || readOnly}
                class="px-3 py-2 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-1.5 shrink-0"
              >
                {#if discordTesting}
                  <InlineSpinner />
                {:else}
                  <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 17h5l-1.405-1.405A2.032 2.032 0 0118 14.158V11a6.002 6.002 0 00-4-5.659V5a2 2 0 10-4 0v.341C7.67 6.165 6 8.388 6 11v3.159c0 .538-.214 1.055-.595 1.436L4 17h5m6 0v1a3 3 0 11-6 0v-1m6 0H9" /></svg>
                {/if}
                Test
              </button>
            </div>
          </div>
          <div class="px-5 py-4">
            <div class="block text-sm font-medium text-text mb-1.5">
              <label for="discord-notify">Notify On</label>
              <Tooltip label="Notify On" text="Choose which backup outcomes this webhook receives. Failures only includes partial backups and backups stopped by the stall watchdog. A job set to Never stays muted." />
            </div>
            <select
              id="discord-notify"
              bind:value={discordNotifyOn}
              disabled={readOnly}
              class="text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
            >
              <option value="always">All backups (success & failure)</option>
              <option value="failure">Failures only</option>
              <option value="never">Disabled</option>
            </select>
            {#if !notificationsOn && discordNotifyOn === 'never' && discordWebhookUrl}
              <p class="mt-2 text-xs text-text-dim">
                Upgrades preserve existing mutes by keeping the webhook and setting Discord to Disabled. Choose another Notify On setting and save to enable Discord backup alerts.
              </p>
            {/if}
          </div>
          <div class="px-5 py-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <div class="block text-sm font-medium text-text mb-1.5">
                <label for="discord-bot-username">Bot Username</label>
                <Tooltip label="Bot Username" text="Overrides the name the webhook posts under. Leave blank to use the webhook's configured name." />
              </div>
              <input
                id="discord-bot-username"
                type="text"
                bind:value={discordBotUsername}
                disabled={readOnly}
                placeholder="Vault"
                class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted max-lg:min-h-11"
              />
            </div>
            <div>
              <div class="block text-sm font-medium text-text mb-1.5">
                <label for="discord-bot-avatar">Bot Avatar URL</label>
                <Tooltip label="Bot Avatar URL" text="Overrides the avatar the webhook posts with. Must be a direct image URL. Leave blank to use the webhook's configured avatar." />
              </div>
              <input
                id="discord-bot-avatar"
                type="url"
                bind:value={discordBotAvatarUrl}
                disabled={readOnly}
                placeholder="https://example.com/avatar.png"
                class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted max-lg:min-h-11"
              />
            </div>
          </div>
          <div class="px-5 py-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <div class="block text-sm font-medium text-text mb-1.5">
                <label for="discord-mention-role">Mention Role ID</label>
                <Tooltip label="Mention Role ID" text="A Discord role ID to ping on alerts (enable Developer Mode, then Server Settings → Roles → Copy ID). Only this role is pinged — @everyone is never used." />
              </div>
              <input
                id="discord-mention-role"
                type="text"
                inputmode="numeric"
                bind:value={discordMentionRoleId}
                disabled={readOnly}
                placeholder="123456789012345678"
                class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted max-lg:min-h-11"
              />
            </div>
            <div>
              <div class="block text-sm font-medium text-text mb-1.5">
                <label for="discord-mention-on">Mention On</label>
                <Tooltip label="Mention On" text="When to ping the role above. Failures only pings on failed or partial backups; All backups pings on every alert this webhook sends." />
              </div>
              <select
                id="discord-mention-on"
                bind:value={discordMentionOn}
                disabled={readOnly}
                class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
              >
                <option value="never">Never</option>
                <option value="failure">Failures only</option>
                <option value="always">All backups</option>
              </select>
            </div>
          </div>
          {#if !readOnly}
          <div class="px-5 py-3 flex flex-wrap items-center justify-end gap-3">
            {@render unsavedNote(dirty.discord, 'discord')}
            <button
              onclick={saveDiscordSettings}
              disabled={discordSaving}
              aria-describedby={dirty.discord ? 'unsaved-discord' : undefined}
              class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2"
            >
              {#if discordSaving}
                <InlineSpinner />
              {/if}
              Save Discord Settings
            </button>
          </div>
          {/if}
        </div>
      </div>

      {/if}

      <!-- === SECURITY TAB === -->
      {#if activeTab === 'security'}
      <!-- Encryption -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-encryption-heading"><span id="settings-encryption-heading">Encryption</span> <Tooltip label="Encryption" text="Uses age encryption. Each job must opt in individually. The passphrase is irrecoverable if lost – store it safely." /></h2>
        </div>
        <div class="divide-y divide-border">
          {#if encryptionEnabled}
            <!-- Description -->
            <div class="px-5 py-4">
              <p class="text-sm text-text-muted leading-relaxed">Keep this passphrase in a safe place, as you will need it to restore your encrypted backups. Download it as an emergency kit file and store it somewhere safe. Encryption keeps your backups private and secure.</p>
            </div>

            {#if isRemoteKeyClient()}
            <div class="px-5 py-4"><ApiKeyLocalOnlyNotice subject="the encryption key and emergency kit" /></div>
            {:else}
            <!-- Download emergency kit -->
            <div class="px-5 py-4 flex items-center justify-between gap-4">
              <div>
                <p class="text-sm font-medium text-text">Download emergency kit</p>
                <p class="text-xs text-text-muted mt-0.5">We recommend saving this encryption key somewhere secure.</p>
              </div>
              <button onclick={downloadEmergencyKit} class="flex items-center gap-2 text-sm font-medium text-vault-text hover:underline transition-colors shrink-0">
                <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.download} /></svg>
                Download
              </button>
            </div>

            <!-- Show passphrase -->
            <div class="px-5 py-4">
              <div class="flex items-center justify-between gap-4">
                <div>
                  <p class="text-sm font-medium text-text">Show my encryption key</p>
                  <p class="text-xs text-text-muted mt-0.5">Please keep your encryption key private.</p>
                </div>
                <button onclick={toggleShowPassphrase} disabled={loadingPassphrase} class="hit-target text-sm font-medium text-vault-text hover:underline transition-colors shrink-0 disabled:opacity-50">
                  {loadingPassphrase ? 'Loading…' : showingPassphrase ? 'Hide' : 'Show'}
                </button>
              </div>
              {#if showingPassphrase}
                <div class="mt-3 px-3 py-2.5 bg-surface border border-border rounded-lg">
                  <code class="text-sm text-text break-all select-all">{revealedPassphrase}</code>
                </div>
              {/if}
            </div>

            {/if}

            <!-- Change passphrase -->
            {#if !isReplicaMode()}
            <div class="px-5 py-4">
              {#if !changingPassphrase}
                <div class="flex items-center justify-between gap-4">
                  <div>
                    <p class="text-sm font-medium text-text">Change encryption key</p>
                    <p class="text-xs text-text-muted mt-0.5">All future backups will use this encryption key.</p>
                  </div>
                  <button onclick={startChangePassphrase} class="hit-target text-sm font-medium text-danger hover:underline transition-colors shrink-0">
                    Change
                  </button>
                </div>
              {:else}
                <div class="space-y-3 max-w-sm">
                  <p class="text-sm font-medium text-text">Change encryption key</p>
                  <p class="text-xs text-warning">Existing encrypted backups will still require the old passphrase to restore.</p>
                  <div>
                    <label for="change-pass" class="block text-xs font-medium text-text-muted mb-1">New passphrase</label>
                    <PasswordInput id="change-pass" bind:value={changeNewPass} bind:show={showChangePassphrase} toggleLabel="Show passphrases" class="w-full px-3 py-2 max-lg:min-h-11 text-sm bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted" />
                  </div>
                  <div>
                    <label for="change-confirm" class="block text-xs font-medium text-text-muted mb-1">Confirm new passphrase</label>
                    <PasswordInput id="change-confirm" bind:value={changeConfirmPass} bind:show={showChangePassphrase} toggleLabel="Show passphrases"
                      aria-invalid={changeMismatch ? 'true' : undefined}
                      aria-describedby={changeMismatch ? 'change-mismatch' : undefined}
                      class="w-full px-3 py-2 max-lg:min-h-11 text-sm bg-surface-3 border {changeMismatch ? 'border-danger' : 'border-border'} rounded-lg text-text placeholder:text-text-muted" />
                  </div>
                  {#if changeMismatch}
                    <p id="change-mismatch" class="text-xs text-danger">Passphrases do not match</p>
                  {/if}
                  <div class="flex items-center gap-2">
                    <button onclick={saveChangePassphrase} aria-describedby={dirty.encryption ? 'unsaved-encryption' : undefined} disabled={encSaving || !changeNewPass || !changeConfirmPass || changeNewPass !== changeConfirmPass} class="px-4 py-2 text-sm font-semibold rounded-lg bg-vault text-on-vault hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
                      {#if encSaving}<InlineSpinner />{/if}
                      {encSaving ? 'Saving…' : 'Update Passphrase'}
                    </button>
                    {@render unsavedNote(dirty.encryption, 'encryption')}
                    <button onclick={cancelChangePassphrase} class="px-4 py-2 text-sm font-medium rounded-lg text-text-muted hover:text-text transition-colors">
                      Cancel
                    </button>
                  </div>
                </div>
              {/if}
            </div>

            <!-- Disable encryption -->
            <div class="px-5 py-3 flex justify-end">
              <button onclick={removeEncryption} disabled={encSaving} class="hit-target text-xs text-text-dim hover:text-danger transition-colors disabled:opacity-50">
                {encSaving ? 'Removing…' : 'Disable encryption'}
              </button>
            </div>
            {/if}
          {:else}
            <div class="px-5 py-4">
              <div class="flex items-center gap-2 mb-3">
                <span class="inline-block w-2 h-2 rounded-full bg-text-dim"></span>
                <span class="text-sm font-medium text-text">No encryption passphrase set</span>
              </div>
              <p class="text-xs text-text-muted mb-4">Set a global passphrase to enable age encryption for backup jobs. Jobs must individually opt-in to encryption. Existing encrypted backups always require the original passphrase to restore.</p>
              {#if !isReplicaMode()}
              <div class="space-y-3 max-w-sm">
                <div>
                  <label for="enc-pass" class="block text-xs font-medium text-text-muted mb-1">Passphrase</label>
                  <PasswordInput id="enc-pass" bind:value={encPassphrase} bind:show={showEncPassphrase} toggleLabel="Show passphrases" class="w-full px-3 py-2 max-lg:min-h-11 text-sm bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted" />
                </div>
                <div>
                  <label for="enc-confirm" class="block text-xs font-medium text-text-muted mb-1">Confirm Passphrase</label>
                  <PasswordInput id="enc-confirm" bind:value={encConfirm} bind:show={showEncPassphrase} toggleLabel="Show passphrases"
                    aria-invalid={encMismatch ? 'true' : undefined}
                    aria-describedby={encMismatch ? 'enc-mismatch' : undefined}
                    class="w-full px-3 py-2 max-lg:min-h-11 text-sm bg-surface-3 border {encMismatch ? 'border-danger' : 'border-border'} rounded-lg text-text placeholder:text-text-muted" />
                </div>
                {#if encMismatch}
                  <p id="enc-mismatch" class="text-xs text-danger">Passphrases do not match</p>
                {/if}
                <button onclick={saveEncryption} aria-describedby={dirty.encryption ? 'unsaved-encryption' : undefined} disabled={encSaving || !encPassphrase || !encConfirm || encPassphrase !== encConfirm} class="px-4 py-2 text-sm font-semibold rounded-lg bg-vault text-on-vault hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
                  {#if encSaving}<InlineSpinner />{/if}
                  {encSaving ? 'Saving…' : 'Set Passphrase'}
                </button>
                {@render unsavedNote(dirty.encryption, 'encryption')}
              </div>
              {/if}
            </div>
          {/if}
        </div>
      </div>

      <!-- Server key (vault.key), #451 -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-server-key-heading"><span id="settings-server-key-heading">Server key</span> <Tooltip label="Server key" text="vault.key seals deduplicated backups and stored credentials. It lives on this server's flash drive." /></h2>
        </div>
        <div class="px-5 py-4 flex items-center justify-between gap-4">
          <div>
            <p class="text-sm font-medium text-text">Download vault.key</p>
            <p class="text-xs text-text-muted mt-0.5">
              Keep a copy somewhere other than this server. If the flash drive is lost, deduplicated backups open only with
              this file, or with the backup passphrase if one was set when they ran.
            </p>
            <p class="text-xs text-warning mt-1">Anyone with this file and access to your backup storage can read your deduplicated backups.</p>
            {#if !encryptionEnabled}
              <p class="text-xs text-danger mt-1">No backup password is set, so this file is the only way to open your deduplicated backups if this server is lost.</p>
            {/if}
          </div>
          {#if !isRemoteKeyClient()}
          <button onclick={downloadServerKey} disabled={serverKeyDownloading} aria-label="Download vault.key" class="hit-target flex items-center gap-2 text-sm font-medium text-vault-text hover:underline transition-colors shrink-0 disabled:opacity-50">
            {#if serverKeyDownloading}<InlineSpinner />{:else}<svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.download} /></svg>{/if}
            Download
          </button>
          {/if}
        </div>
        {#if isRemoteKeyClient()}
        <div class="px-5 pb-4"><ApiKeyLocalOnlyNotice subject="vault.key" /></div>
        {/if}
      </div>

      <!-- API Access -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-api-access-heading"><span id="settings-api-access-heading">API Access</span> <Tooltip label="API Access" text="Only needed for replication between Vault servers, and for Home Assistant when Vault is bound to this server&apos;s LAN IP. Using Vault from the Unraid web UI never needs a key." /></h2>
        </div>
        <div class="divide-y divide-border">
          {#if apiKeyEnabled}
            <!-- Status -->
            <div class="px-5 py-4">
              <div class="flex items-center gap-2 mb-2">
                <span class="inline-block w-2 h-2 rounded-full bg-success"></span>
                <span class="text-sm font-medium text-text">API key active</span>
              </div>
              <p class="text-xs text-text-muted">Replication and Home Assistant use this key in the <code class="bg-surface px-1 rounded">X-API-Key</code> header. The Unraid web UI doesn't need it.</p>
            </div>

            {#if isRemoteKeyClient()}
            <div class="px-5 py-4"><ApiKeyLocalOnlyNotice subject="the API key" /></div>
            {:else}
            <!-- Reveal key -->
            <div class="px-5 py-4">
              <div class="flex items-center justify-between gap-4">
                <div>
                  <p class="text-sm font-medium text-text">Show API key</p>
                  <p class="text-xs text-text-muted mt-0.5">Reveal the key to copy it for external integrations.</p>
                </div>
                <button onclick={toggleApiKeyReveal} disabled={apiKeyLoading} class="hit-target text-sm font-medium text-vault-text hover:underline transition-colors shrink-0 disabled:opacity-50">
                  {apiKeyLoading ? 'Loading…' : apiKeyShowing ? 'Hide' : 'Show'}
                </button>
              </div>
              {#if apiKeyShowing && apiKeyRevealed}
                <div class="mt-3 flex items-center gap-2">
                  <div class="flex-1 px-3 py-2.5 bg-surface border border-border rounded-lg">
                    <code class="text-sm text-text break-all select-all">{apiKeyRevealed}</code>
                  </div>
                  <button onclick={copyApiKey} class="shrink-0 p-2 text-text-muted hover:text-text transition-colors" aria-label="Copy API key">
                    <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.copy} /></svg>
                  </button>
                </div>
              {/if}
            </div>

            <!-- Rotate key -->
            {#if !isReplicaMode()}
            <div class="px-5 py-4 flex items-center justify-between gap-4">
              <div>
                <p class="text-sm font-medium text-text">Rotate API key</p>
                <p class="text-xs text-text-muted mt-0.5">Replace with a new key. Existing integrations will need the new key.</p>
              </div>
              <button onclick={rotateApiKey} disabled={apiKeyGenerating} class="text-sm font-medium text-warning hover:underline transition-colors shrink-0 disabled:opacity-50">
                {apiKeyGenerating ? 'Rotating…' : 'Rotate'}
              </button>
            </div>

            <!-- Revoke key -->
            <div class="px-5 py-3 flex justify-end">
              {#if confirmApiKeyRevoke}
                <div class="flex items-center gap-2">
                  <span class="text-xs text-danger">Revoke key and refuse all remote clients?</span>
                  <button onclick={revokeApiKey} disabled={apiKeyRevoking} class="text-xs font-medium text-danger hover:underline transition-colors disabled:opacity-50">
                    {apiKeyRevoking ? 'Revoking…' : 'Yes, revoke'}
                  </button>
                  <button onclick={() => confirmApiKeyRevoke = false} class="text-xs text-text-muted hover:text-text transition-colors">
                    Cancel
                  </button>
                </div>
              {:else}
                <button onclick={() => confirmApiKeyRevoke = true} disabled={apiKeyRevoking} class="text-xs text-text-dim hover:text-danger transition-colors disabled:opacity-50">
                  Revoke API key
                </button>
              {/if}
            </div>
            {/if}
            {/if}
          {:else}
            <div class="px-5 py-4">
              <div class="flex items-center gap-2 mb-3">
                <span class="inline-block w-2 h-2 rounded-full bg-text-dim"></span>
                <span class="text-sm font-medium text-text">No API key configured</span>
              </div>
              <p class="text-xs text-text-muted mb-4">You don't need a key to use Vault from the Unraid web UI. Generate one only for replication between Vault servers, or for Home Assistant when Vault is bound to this server's LAN IP.</p>
              {#if !isReplicaMode()}
              <button onclick={generateApiKey} disabled={apiKeyGenerating} class="px-4 py-2 text-sm font-semibold rounded-lg bg-vault text-on-vault hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
                {#if apiKeyGenerating}<InlineSpinner />{/if}
                {apiKeyGenerating ? 'Generating…' : 'Generate API Key'}
              </button>
              {:else}
              <p class="text-xs text-text-muted">On a replica, run <code class="bg-surface px-1 rounded">vault api-key generate</code> on the host or in its container.</p>
              {/if}
            </div>
          {/if}
        </div>
      </div>

      {#if !readOnly}
        <AssistantKeys remote={isRemoteKeyClient()} notify={showToast} />
      {/if}

      {/if}

      <!-- === GENERAL TAB (cont.) === -->
      {#if activeTab === 'general'}

      <!-- Docker Appdata Path -->
      <div id="set-appdata" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-docker-appdata-path-heading"><span id="settings-docker-appdata-path-heading">Docker Appdata Path</span> <Tooltip label="Docker Appdata Path" text="The root directory where Docker containers store their configuration and runtime data on Unraid. Container backup jobs derive included mounts from this path by default." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Where Docker container configurations live. Non-appdata mounts are excluded from container backups by default to prevent accidental multi-terabyte media backups.</p>
        </div>
        <div class="p-5 space-y-4">
          <div>
            <span class="text-xs text-text-muted block mb-1.5">Appdata Directory</span>
            <div class="flex gap-2 items-end">
              <div class="flex-1" class:pointer-events-none={readOnly}>
                <PathBrowser bind:value={appdataPath} includeZfs={true} />
              </div>
              {#if !readOnly}
              <button onclick={saveAppdataPath} aria-describedby={dirty.appdata ? 'unsaved-appdata' : undefined} disabled={appdataSaving || !appdataPath} class="px-3 py-2 bg-vault text-on-vault text-sm rounded-lg hover:bg-vault-dark disabled:opacity-50 transition-colors shrink-0 flex items-center gap-2">
                {#if appdataSaving}<InlineSpinner />{/if}
                Apply
              </button>
              {/if}
            </div>
            {@render unsavedNote(dirty.appdata, 'appdata', 'mt-2')}
            {#if appdataPath !== appdataDefault && !readOnly}
              <button onclick={resetAppdataPath} disabled={appdataSaving} class="mt-2 text-xs text-vault-text hover:underline">
                Reset to default ({appdataDefault})
              </button>
            {/if}
          </div>
        </div>
      </div>

      <!-- Staging Directory -->
      {#if stagingInfo}
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text" aria-labelledby="settings-temporary-work-area-heading"><span id="settings-temporary-work-area-heading">Temporary Work Area</span> <Tooltip label="Temporary Work Area" text="The staging directory is where Vault temporarily assembles backup archives before sending them to the final storage destination." /></h2>
          <p class="text-xs text-text-muted mt-0.5">Where Vault assembles backup files before transferring them to storage.</p>
        </div>
        <div class="p-5 space-y-4">
          <div>
            <p class="text-sm text-text font-mono">{stagingInfo.resolved_path}</p>
            <p class="text-xs text-text-muted mt-0.5">
              {stagingInfo.source === 'override' ? 'Custom location' :
               stagingInfo.source === 'destination' ? 'Staged beside local destination' :
               stagingInfo.source === 'cache' ? 'Using SSD cache for fast backup processing' :
               stagingInfo.source === 'local-storage' ? 'Local storage fallback' :
               'System temp fallback'}
            </p>
          </div>

          {#if stagingInfo.disk_total_bytes > 0}
            {@const usedPct = ((stagingInfo.disk_total_bytes - stagingInfo.disk_free_bytes) / stagingInfo.disk_total_bytes) * 100}
            <div>
              <div class="h-2 rounded-full bg-surface overflow-hidden">
                <div class="h-full rounded-full transition-all {usedPct > 90 ? 'bg-danger' : usedPct > 70 ? 'bg-warning' : 'bg-success'}"
                     style="width: {usedPct.toFixed(1)}%"></div>
              </div>
              <p class="text-xs text-text-muted mt-1">
                {formatBytes(stagingInfo.disk_free_bytes)} free of {formatBytes(stagingInfo.disk_total_bytes)}
              </p>
            </div>
          {/if}

          <div>
            <span class="text-xs text-text-muted block mb-1.5">Custom Location</span>
            <p class="text-xs text-text-dim mb-2">Override the automatic location. Use this if you want backups to be assembled on a specific drive. NVMe-backed ZFS pools are automatically prioritized when detected.</p>
            <div class="flex gap-2 items-end">
              <div class="flex-1" class:pointer-events-none={readOnly}>
                <!-- Browsing only fills the field; Apply commits it, matching a
                     typed path so neither entry route saves without a click. -->
                <PathBrowser bind:value={stagingOverrideInput} includeZfs={true} />
              </div>
              {#if !readOnly}
              <button onclick={saveStagingOverride} aria-describedby={dirty.staging ? 'unsaved-staging' : undefined} disabled={stagingSaving || !stagingOverrideInput} class="px-3 py-2 bg-vault text-on-vault text-sm rounded-lg hover:bg-vault-dark disabled:opacity-50 transition-colors shrink-0 flex items-center gap-2">
                {#if stagingSaving}<InlineSpinner />{/if}
                Apply
              </button>
              {/if}
            </div>
            {@render unsavedNote(dirty.staging, 'staging', 'mt-2')}
            {#if stagingInfo.override && !readOnly}
              <button onclick={resetStagingOverride} disabled={stagingSaving} class="mt-2 text-xs text-vault-text hover:underline">
                Reset to automatic
              </button>
            {/if}
          </div>


        </div>
      </div>
      {/if}

      <!-- History Retention -->
      <div id="set-history" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 id="set-history-heading" class="text-base font-semibold text-text">History Retention</h2>
          <p class="text-xs text-text-muted mt-0.5">How long to keep backup/restore run history. Recoverable backups are not affected - they follow each job's own retention.</p>
        </div>
        <div class="p-5 flex flex-wrap items-center gap-2">
          <select bind:value={historyRetention} disabled={readOnly} aria-labelledby="set-history-heading"
            class="px-2.5 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text cursor-pointer max-lg:min-h-11">
            <option value="30">30 days</option>
            <option value="90">90 days</option>
            <option value="180">6 months</option>
            <option value="365">1 year</option>
            <option value="730">2 years</option>
            <option value="0">Keep everything</option>
          </select>
          {#if !readOnly}
          <button type="button" onclick={saveHistoryRetention} disabled={historyRetentionSaving}
            aria-describedby={dirty.history ? 'unsaved-history' : undefined}
            class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2">
            {#if historyRetentionSaving}<InlineSpinner />{/if}
            Save
          </button>
          {@render unsavedNote(dirty.history, 'history')}
          {/if}
        </div>
      </div>

      <!-- Server Info -->
      <div id="set-server" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Server Information</h2>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Status</span>
            <span class="text-sm font-medium {health?.status === 'ok' ? 'text-success' : 'text-danger'}">
              {health?.status === 'ok' ? 'Online' : 'Offline'}
            </span>
          </div>
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Version</span>
            <span class="text-sm font-medium text-text">{health?.version || 'Unknown'}</span>
          </div>
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">API Endpoint</span>
            <code class="text-xs bg-surface-3 text-text-muted px-2 py-1 rounded">{window.location.origin}/api/v1</code>
          </div>

        </div>
      </div>

      {/if}

      <!-- === REFERENCE TAB === -->
      {#if activeTab === 'reference'}
      <!-- Online documentation -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Documentation</h2>
        </div>
        <div class="p-5">
          <p class="text-sm text-text-muted mb-4">
            The full Vault manual (getting started, guides, and a complete settings reference) is published online and stays in sync with each release.
          </p>
          <a href="https://tinkerologie.github.io/vault/" target="_blank" rel="noopener"
            aria-label="Open documentation (opens in a new tab)"
            class="inline-flex items-center gap-2 px-3 py-1.5 text-sm font-medium text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors">
            <svg aria-hidden="true" class="w-4 h-4" viewBox="0 0 24 24" fill="currentColor"><path d="M6 2a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8l-6-6H6zm7 1.5L18.5 9H13V3.5zM8 12h8v1.5H8V12zm0 3h6v1.5H8V15z"/></svg>
            Open documentation
          </a>
        </div>
      </div>

      <!-- Compression Info -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Compression Guide</h2>
        </div>
        <div class="p-5">
          <p class="text-sm text-text-muted mb-4">Each backup job can choose its own compression. Here's how they compare:</p>
          <div class="overflow-x-auto">
            <table class="w-full text-sm">
              <thead>
                <tr class="text-left text-text-muted border-b border-border">
                  <th class="pb-2 pr-4 font-medium">Algorithm</th>
                  <th class="pb-2 pr-4 font-medium">Speed</th>
                  <th class="pb-2 pr-4 font-medium">Ratio</th>
                  <th class="pb-2 font-medium">Best For</th>
                </tr>
              </thead>
              <tbody class="text-text">
                <tr class="border-b border-border/50">
                  <td class="py-2 pr-4 font-medium">
                    Zstandard
                    <span class="ml-1.5 text-2xs px-1.5 py-0.5 rounded bg-vault/20 text-vault-text font-semibold uppercase">recommended</span>
                  </td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                    </div>
                  </td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                    </div>
                  </td>
                  <td class="py-2 text-xs text-text-muted">Best all-rounder. Fast compression & decompression with strong ratios. Industry standard for backups.</td>
                </tr>
                <tr class="border-b border-border/50">
                  <td class="py-2 pr-4 font-medium">Gzip</td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                    </div>
                  </td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-info"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                    </div>
                  </td>
                  <td class="py-2 text-xs text-text-muted">Universal compatibility. Moderate speed. Good if restoring on systems without zstd.</td>
                </tr>
                <tr>
                  <td class="py-2 pr-4 font-medium">None</td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                      <div class="w-2 h-2 rounded-full bg-success"></div>
                    </div>
                  </td>
                  <td class="py-2 pr-4">
                    <div class="flex gap-0.5">
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                      <div class="w-2 h-2 rounded-full bg-surface-4"></div>
                    </div>
                  </td>
                  <td class="py-2 text-xs text-text-muted">Fastest backup/restore. Use when storage space is not a concern or data is already compressed.</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <!-- Backup Type Guide -->
      <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Backup Type Guide</h2>
        </div>
        <div class="p-5">
          <div class="overflow-x-auto">
            <table class="w-full text-sm">
              <thead>
                <tr class="border-b border-border">
                  <th class="text-left py-2 pr-4 text-text-muted font-medium">Type</th>
                  <th class="text-left py-2 pr-4 text-text-muted font-medium">Description</th>
                  <th class="text-left py-2 pr-4 text-text-muted font-medium">Speed</th>
                  <th class="text-left py-2 text-text-muted font-medium">Storage</th>
                </tr>
              </thead>
              <tbody class="text-text">
                <tr class="border-b border-border/50">
                  <td class="py-2 pr-4 font-medium">Full</td>
                  <td class="py-2 pr-4">Complete backup every time</td>
                  <td class="py-2 pr-4">Slowest</td>
                  <td class="py-2">Largest</td>
                </tr>
                <tr class="border-b border-border/50">
                  <td class="py-2 pr-4 font-medium">Incremental</td>
                  <td class="py-2 pr-4">Only changes since last backup (any type)</td>
                  <td class="py-2 pr-4">Fastest</td>
                  <td class="py-2">Smallest</td>
                </tr>
                <tr>
                  <td class="py-2 pr-4 font-medium">Differential</td>
                  <td class="py-2 pr-4">Changes since last full backup</td>
                  <td class="py-2 pr-4">Medium</td>
                  <td class="py-2">Medium</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      {/if}

      <!-- === GENERAL TAB (cont.) === -->
      {#if activeTab === 'general'}

      <!-- Database Location -->
      {#if databaseInfo}
      <div id="set-database" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Database Location</h2>
          <p class="text-xs text-text-muted mt-0.5">Vault's database tracks your jobs, schedules, and restore points. The storage mode determines where this data is written.</p>
        </div>
        <div class="divide-y divide-border">
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Mode <Tooltip label="Database mode" text="Where Vault keeps its working database. Hybrid: in RAM for speed, saved to SSD periodically (recommended). Direct SSD: every change written straight to SSD. Legacy USB: writes to the boot flash drive – wears it out, not recommended." /></span>
            <span class="text-sm font-medium text-text">
              {#if databaseInfo.mode === 'hybrid'}
                Hybrid – runs in memory for speed, saves to SSD periodically
              {:else if databaseInfo.mode === 'direct'}
                Direct SSD
              {:else}
                Legacy USB
              {/if}
            </span>
          </div>
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted" title="Where the database currently operates from. In hybrid mode this is in RAM.">Active database</span>
            <span class="text-sm font-mono text-text truncate ml-4">{databaseInfo.working_path}</span>
          </div>
          {#if databaseInfo.snapshot_path}
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Saved copy</span>
            <span class="text-sm font-mono text-text truncate ml-4">{databaseInfo.snapshot_path}</span>
          </div>
          {/if}
          {#if databaseInfo.last_snapshot}
          {@const snapDate = new Date(databaseInfo.last_snapshot)}
          {#if snapDate.getFullYear() > 1970}
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Last saved</span>
            <span class="text-sm text-text">{formatDate(databaseInfo.last_snapshot)}</span>
          </div>
          {/if}
          {/if}
          {#if databaseInfo.snapshot_size_bytes}
          <div class="px-5 py-3 flex items-center justify-between">
            <span class="text-sm text-text-muted">Saved copy size</span>
            <span class="text-sm text-text">{formatBytes(databaseInfo.snapshot_size_bytes)}</span>
          </div>
          {/if}
        </div>
        {#if databaseInfo.mode === 'hybrid' && !isReplicaMode()}
        <div class="px-5 py-4 border-t border-border flex items-start justify-between gap-4">
          <div class="space-y-1">
            <div class="flex items-center gap-1.5">
              <span class="text-sm font-medium text-text">USB flash backup</span>
              <Tooltip label="USB flash backup" text="Keeps a shadow copy (vault.db.backup) on the boot flash drive for pool-loss recovery. Your mounted pool Configuration Snapshot and any remote Database Backups are stored separately." />
            </div>
            <p class="text-xs text-text-muted">
              Keep a shadow copy on the boot flash drive. Disabling removes the boot-device recovery copy (<code class="font-mono">vault.db.backup</code>), while your mounted pool Configuration Snapshot and any remote Database Backups remain separate.
            </p>
            {#if usbBackupSaving}
              <p class="text-xs text-text-muted flex items-center gap-1.5"><InlineSpinner /> Updating USB flash backup…</p>
            {/if}
            {#if usbBackupWarning}
              <p class="text-xs text-hue-amber" role="status">{usbBackupWarning}</p>
            {/if}
            {#if usbBackupError}
              <p class="text-xs text-danger" role="alert">{usbBackupError}</p>
            {/if}
          </div>
          <Switch
            size="md"
            checked={usbBackupEnabled}
            onchange={toggleUSBBackup}
            disabled={usbBackupSaving || snapshotPathSaving || readOnly}
            label="Toggle USB flash backup"
          />
        </div>
        <div class="px-5 py-4 border-t border-border">
          <span class="text-xs text-text-muted block mb-1.5">Custom save location <Tooltip label="Custom save location" text="Overrides where the persistent database snapshot is saved." /></span>
          <p class="text-xs text-text-dim mb-2">Choose where the persistent database copy is stored. Defaults to SSD cache. ZFS zpools are also available as high-performance locations.</p>
          <div class="flex gap-2 items-end">
            <div class="flex-1">
              <!-- Browsing only fills the field. Applying moves the database and
                   removes the previous location, so it must be a deliberate
                   click rather than a side effect of confirming a folder. -->
              <PathBrowser bind:value={snapshotPathInput} includeZfs={true} />
            </div>
            <button onclick={saveSnapshotPath} aria-describedby={dirty.database ? 'unsaved-database' : undefined} disabled={snapshotPathSaving || usbBackupSaving || !snapshotPathInput} class="px-3 py-2 bg-vault text-on-vault text-sm rounded-lg hover:bg-vault-dark disabled:opacity-50 transition-colors shrink-0 flex items-center gap-2">
              {#if snapshotPathSaving}<InlineSpinner />{/if}
              Apply
            </button>
          </div>
          {@render unsavedNote(dirty.database, 'database', 'mt-2')}
          {#if databaseInfo.snapshot_path_override}
            <button onclick={resetSnapshotPath} disabled={snapshotPathSaving || usbBackupSaving} class="mt-2 text-xs text-vault-text hover:underline disabled:opacity-50">
              Reset to default
            </button>
          {/if}
        </div>
        {/if}
        {#if databaseInfo.mode === 'legacy_usb'}
        <div class="px-5 py-3 bg-hue-amber-bg/10 border-t border-hue-amber-bg/20">
          <p class="text-xs text-hue-amber">No cache drive detected. Database writes go directly to the USB flash drive, which may reduce its lifespan. Add a cache drive to your server, or set a custom save location above to avoid writing to the USB drive.</p>
        </div>
        {/if}
      </div>
      {/if}

      <!-- Memory (issue #500) -->
      <div id="set-memory" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border flex items-start justify-between gap-3">
          <div>
            <h2 class="text-base font-semibold text-text" aria-labelledby="settings-memory-heading"><span id="settings-memory-heading">Memory</span> <Tooltip label="Memory" text="Live memory and garbage-collector figures for the Vault daemon. Use them to size the memory limit and to spot regressions." /></h2>
            <p class="text-xs text-text-muted mt-0.5">The daemon's memory use and an optional soft limit.</p>
          </div>
          <button
            onclick={refreshRuntime}
            disabled={runtimeLoading}
            class="hit-target flex items-center gap-2 text-sm font-medium text-vault-text hover:underline transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
          >
            {#if runtimeLoading}<InlineSpinner />{/if}
            Refresh
          </button>
        </div>
        <div class="p-5 space-y-4">
          {#if runtimeInfo}
          {@const rt = runtimeInfo.runtime}
          <dl class="grid grid-cols-2 sm:grid-cols-4 gap-x-4 gap-y-3 text-sm" data-testid="runtime-stats">
            <div><dt class="text-xs text-text-muted">Heap in use</dt><dd class="text-text">{formatBytes(rt.heap_live_bytes)}</dd></div>
            <div><dt class="text-xs text-text-muted">Go memory total</dt><dd class="text-text">{formatBytes(rt.go_total_bytes)}</dd></div>
            <div><dt class="text-xs text-text-muted">Resident (RSS)</dt><dd class="text-text">{rt.rss_bytes ? formatBytes(rt.rss_bytes) : '—'}</dd></div>
            <div><dt class="text-xs text-text-muted">Peak RSS</dt><dd class="text-text">{rt.peak_rss_bytes ? formatBytes(rt.peak_rss_bytes) : '—'}</dd></div>
            <div><dt class="text-xs text-text-muted">GC CPU share</dt><dd class="text-text">{((rt.gc_cpu_fraction || 0) * 100).toFixed(1)}%</dd></div>
            <div><dt class="text-xs text-text-muted">GC cycles</dt><dd class="text-text">{(rt.num_gc ?? 0).toLocaleString()}</dd></div>
            <div><dt class="text-xs text-text-muted">Goroutines</dt><dd class="text-text">{(rt.num_goroutine ?? 0).toLocaleString()}</dd></div>
            <div>
              <dt class="text-xs text-text-muted">Memory limit</dt>
              <dd class="text-text" data-testid="runtime-limit">
                {runtimeInfo.memory_limit?.limit_bytes ? formatBytes(runtimeInfo.memory_limit.limit_bytes) : 'None'}
                <span class="text-xs text-text-muted">({formatLimitSource(runtimeInfo.memory_limit?.source)})</span>
              </dd>
            </div>
          </dl>
          {:else if runtimeLoading}
          <p class="text-sm text-text-muted flex items-center gap-2"><InlineSpinner /> Loading…</p>
          {:else}
          <p class="text-sm text-text-muted">Memory statistics are unavailable.</p>
          {/if}

          <div class="border-t border-border pt-4 space-y-3">
            <div class="block text-sm font-medium text-text-muted">
              <label for="memory-limit-mb">Memory limit (MiB)</label>
              <Tooltip label="Memory limit (MiB)" text="A soft limit: when Vault's heap approaches it, the Go garbage collector works harder to stay under it. Set it above the backup working set, or the collector runs almost continuously and backups slow down. 0 turns it off. Applied immediately; no restart needed." />
            </div>
            <div class="flex flex-col sm:flex-row gap-2">
              <input
                id="memory-limit-mb"
                type="number"
                min="0"
                max="1048576"
                step="64"
                bind:value={memoryLimitMb}
                disabled={readOnly}
                placeholder="0"
                class="w-full sm:w-48 px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted max-lg:min-h-11"
              />
              {#if !readOnly}
              <button
                onclick={saveMemoryLimit}
                disabled={memoryLimitSaving}
                aria-describedby={dirty.memory ? 'unsaved-memory' : undefined}
                class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center justify-center gap-2"
              >
                {#if memoryLimitSaving}<InlineSpinner />{/if}
                Save Memory Limit
              </button>
              {@render unsavedNote(dirty.memory, 'memory')}
              {/if}
            </div>
            <p class="text-xs text-text-muted">
              0 = off (the default). Otherwise 512 MiB or more.
              {#if runtimeInfo?.suggested_limit_mb}
                About 12% of this server's RAM would be {runtimeInfo.suggested_limit_mb.toLocaleString()} MiB.
              {/if}
            </p>
            {#if runtimeInfo?.memory_limit?.environment_override}
            <p class="text-xs text-hue-amber" data-testid="memory-env-override">
              The GOMEMLIMIT environment variable is set and takes precedence over this setting.
            </p>
            {/if}
            {#if runtimeInfo?.upload_warnings?.length}
            <div class="px-3 py-2 rounded-lg bg-hue-amber-bg/10 border border-hue-amber-bg/20 space-y-1" data-testid="memory-upload-warnings">
              <p class="text-xs font-medium text-hue-amber">S3 upload buffers can exceed this limit:</p>
              <ul class="text-xs text-hue-amber list-disc pl-4">
                {#each runtimeInfo.upload_warnings as w (w.job_id)}
                <li>{w.job_name} → {w.destination}: up to {formatBytes(w.estimate_bytes)} (part size × 5 × parallel uploads)</li>
                {/each}
              </ul>
              <p class="text-xs text-text-muted">Raise the limit, lower the destination's part size, or reduce the job's parallel uploads. Other work running at the same time (verification, replication, mounts) needs memory too.</p>
            </div>
            {/if}
          </div>
        </div>
      </div>

      <!-- Diagnostics -->
      <div id="set-diagnostics" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">Diagnostics</h2>
        </div>
        <div class="p-5 space-y-3">
          <p class="text-sm text-text-muted leading-relaxed">
            Download a diagnostics bundle containing system information, job configurations, recent run history, and activity logs. Sensitive data such as passwords and API keys are automatically redacted.
          </p>
          <button
            onclick={downloadDiagnostics}
            disabled={diagnosticsDownloading}
            class="hit-target flex items-center gap-2 text-sm font-medium text-vault-text hover:underline transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
          >
            {#if diagnosticsDownloading}
              <InlineSpinner />
              Generating...
            {:else}
              <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.fileDownload} />
              </svg>
              Download diagnostics bundle
            {/if}
          </button>
        </div>
      </div>

      <!-- About Vault – single merged card -->
      <div id="set-about" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
        <div class="px-5 py-4 border-b border-border">
          <h2 class="text-base font-semibold text-text">About Vault</h2>
        </div>
        <div class="p-5">
          <p class="text-sm text-text-muted leading-relaxed max-w-[70ch]">
            Vault is a backup and restore manager for Unraid servers. It automates scheduled, encrypted backups of Docker containers, libvirt VMs, plugins, ZFS datasets, and arbitrary folders (including the Unraid flash drive) to a wide range of storage destinations &mdash; local paths, SFTP, SMB/CIFS, NFS, WebDAV, and S3-compatible object stores (AWS S3, Backblaze B2, MinIO, Cloudflare R2, Wasabi).
          </p>

          <div class="mt-5 pt-4 border-t border-border">
            <div class="flex items-center gap-3 flex-wrap">
              <span class="text-sm font-medium text-text">Version <span class="font-mono">{currentVersion}</span></span>
              {#if aboutStatus.label}
                <span class="text-xs px-2 py-0.5 rounded {aboutBadgeClass}">{aboutStatus.label}</span>
              {/if}
              {#if aboutStatus.note}
                <span class="text-xs text-text-muted">{aboutStatus.note}</span>
              {/if}
            </div>
            {#if aboutReleasedNote}
              <p class="text-xs text-text-muted mt-1">{aboutReleasedNote}</p>
            {/if}
          </div>

          <div class="mt-4 flex items-center gap-4 flex-wrap">
            <button
              type="button"
              onclick={() => (aboutModalOpen = true)}
              disabled={aboutLoading || releases.length === 0}
              class="px-3 py-1.5 text-sm font-medium text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
            >
              View Changelog
            </button>
            <a href="https://github.com/tinkerologie/vault" target="_blank" rel="noopener"
              class="hit-target text-sm text-vault-text hover:underline transition-colors flex items-center gap-2">
              <svg aria-hidden="true" class="w-4 h-4" viewBox="0 0 24 24" fill="currentColor"><path d="M12 0c-6.626 0-12 5.373-12 12 0 5.302 3.438 9.8 8.207 11.387.599.111.793-.261.793-.577v-2.234c-3.338.726-4.033-1.416-4.033-1.416-.546-1.387-1.333-1.756-1.333-1.756-1.089-.745.083-.729.083-.729 1.205.084 1.839 1.237 1.839 1.237 1.07 1.834 2.807 1.304 3.492.997.107-.775.418-1.305.762-1.604-2.665-.305-5.467-1.334-5.467-5.931 0-1.311.469-2.381 1.236-3.221-.124-.303-.535-1.524.117-3.176 0 0 1.008-.322 3.301 1.23.957-.266 1.983-.399 3.003-.404 1.02.005 2.047.138 3.006.404 2.291-1.552 3.297-1.23 3.297-1.23.653 1.653.242 2.874.118 3.176.77.84 1.235 1.911 1.235 3.221 0 4.609-2.807 5.624-5.479 5.921.43.372.823 1.102.823 2.222v3.293c0 .319.192.694.801.576 4.765-1.589 8.199-6.086 8.199-11.386 0-6.627-5.373-12-12-12z"/></svg>
              GitHub Repository
            </a>
            <a href="https://github.com/sponsors/ruaan-deysel" target="_blank" rel="noopener"
              class="hit-target text-sm text-vault-text hover:underline transition-colors flex items-center gap-2">
              <svg aria-hidden="true" class="w-4 h-4" viewBox="0 0 24 24" fill="currentColor"><path d="M12 21.35l-1.45-1.32C5.4 15.36 2 12.28 2 8.5 2 5.42 4.42 3 7.5 3c1.74 0 3.41.81 4.5 2.09C13.09 3.81 14.76 3 16.5 3 19.58 3 22 5.42 22 8.5c0 3.78-3.4 6.86-8.55 11.54L12 21.35z"/></svg>
              Sponsor
            </a>
          </div>
        </div>
      </div>

      <ChangelogModal
        show={aboutModalOpen}
        onclose={() => (aboutModalOpen = false)}
        {releases}
        {currentVersion}
        latestTag={latest?.tag ?? ''}
      />
      {/if}
    </div>
  {/if}
</div>

<ConfirmDialog
  show={confirmEncRemoval}
  title="Remove Encryption"
  message="Remove encryption passphrase? Existing encrypted backups will still require the original passphrase to restore."
  confirmLabel="Remove"
  variant="danger"
  onconfirm={doRemoveEncryption}
  oncancel={() => { confirmEncRemoval = false }}
/>

<ConfirmDialog
  show={answerLeave !== null}
  title="Discard changes?"
  message={`Unsaved changes in ${unsavedSections.join(', ')} will be lost.`}
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={() => answerLeave?.(true)}
  oncancel={() => answerLeave?.(false)}
/>

<style>
  /* Fields and cards stop clear of the sticky Jump-to bar when focused or
     jumped to (#715). The offset is the bar's measured height. */
  .settings-panel :global(:is(input, select, textarea, button, summary, [id^='set-'])) {
    scroll-margin-top: var(--sticky-offset, 0px);
  }
</style>
