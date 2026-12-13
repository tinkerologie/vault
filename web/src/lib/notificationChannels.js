// Notification Channel form helpers (ADR 0015). The server owns validation;
// these describe how each provider's settings are entered. A provider added
// in Go needs an entry here to be configurable from the UI.

/** The value reads return in place of a stored secret. */
export const REDACTION_MARKER = '••••••••'

/**
 * @typedef {{ key: string, label: string, kind?: 'secret' | 'url' | 'text' | 'select' | 'number',
 *   required?: boolean, placeholder?: string, help?: string, inputmode?: string,
 *   options?: { value: string, label: string }[], min?: number, max?: number,
 *   lanUrl?: boolean, showIf?: { key: string, equals: string },
 *   warn?: { value: string, text: string } }} ProviderField
 *
 * Number fields are text inputs with a numeric keypad, so text that isn't a
 * number reaches the form's check instead of being read as blank.
 * `lanUrl` marks an operator-chosen address that may use plain http:// on the
 * LAN (the form warns); `showIf` shows a field only while another setting
 * has a given value; `warn` shows a note while a field holds a given value.
 */

const AUTO = { value: '', label: 'Automatic (from the alert’s severity)' }

/** @type {Record<string, ProviderField[]>} */
export const PROVIDER_FIELDS = {
  unraid: [],
  discord: [
    {
      key: 'webhook_url', label: 'Webhook URL', kind: 'secret', required: true,
      placeholder: 'https://discord.com/api/webhooks/…',
      help: 'Server Settings → Integrations → Webhooks → Copy Webhook URL. Stored encrypted.',
    },
    { key: 'bot_username', label: 'Bot Username', placeholder: 'Vault', help: 'Leave blank to use the webhook’s own name.' },
    { key: 'bot_avatar_url', label: 'Bot Avatar URL', kind: 'url', placeholder: 'https://example.com/avatar.png', help: 'A direct image URL. Leave blank to use the webhook’s avatar.' },
    { key: 'mention_role_id', label: 'Mention Role ID', inputmode: 'numeric', placeholder: '123456789012345678', help: 'A role to ping. @everyone is never used.' },
    {
      key: 'mention_on', label: 'Mention On', kind: 'select',
      options: [
        { value: 'never', label: 'Never' },
        { value: 'failure', label: 'Failures and warnings' },
        { value: 'always', label: 'Every alert' },
      ],
    },
  ],
  ntfy: [
    {
      key: 'server_url', label: 'Server URL', kind: 'url', lanUrl: true, placeholder: 'https://ntfy.sh',
      help: 'Leave blank for ntfy.sh. A self-hosted server on your LAN may use http://.',
    },
    {
      key: 'topic', label: 'Topic', required: true, placeholder: 'vault-alerts',
      help: 'Letters, digits, - and _. On ntfy.sh anyone who knows the topic can read it, so choose one that is hard to guess.',
    },
    { key: 'token', label: 'Access Token', kind: 'secret', placeholder: 'tk_…', help: 'For protected topics. Use a token or a username and password, not both. Stored encrypted.' },
    { key: 'username', label: 'Username' },
    { key: 'password', label: 'Password', kind: 'secret', help: 'Stored encrypted.' },
    {
      key: 'priority', label: 'Priority', kind: 'select',
      help: 'Automatic sends failures at 4 (high), warnings at 3 and successes at 2 (low).',
      options: [AUTO, { value: '1', label: '1 – Min' }, { value: '2', label: '2 – Low' }, { value: '3', label: '3 – Default' }, { value: '4', label: '4 – High' }, { value: '5', label: '5 – Urgent' }],
    },
  ],
  pushover: [
    { key: 'token', label: 'Application Token', kind: 'secret', required: true, help: 'From your Pushover application’s page. Stored encrypted.' },
    { key: 'user_key', label: 'User Key', kind: 'secret', required: true, help: 'Your user or group key from the Pushover dashboard. Stored encrypted.' },
    { key: 'device', label: 'Devices', placeholder: 'iphone,ipad', help: 'Leave blank for all of your devices, or list device names separated by commas.' },
    { key: 'sound', label: 'Sound', placeholder: 'pushover', help: 'A Pushover sound name. Leave blank for your default.' },
    {
      key: 'priority', label: 'Priority', kind: 'select',
      help: 'Automatic sends failures as High, warnings as Normal and successes as Low. Emergency repeats until acknowledged.',
      options: [AUTO, { value: '-2', label: 'Lowest (no notification)' }, { value: '-1', label: 'Low (quiet)' }, { value: '0', label: 'Normal' }, { value: '1', label: 'High (bypasses quiet hours)' }, { value: '2', label: 'Emergency (repeats until acknowledged)' }],
    },
    { key: 'retry', label: 'Retry (seconds)', kind: 'number', min: 30, max: 10800, placeholder: '60', showIf: { key: 'priority', equals: '2' }, help: 'How often an emergency alert repeats. At least 30 seconds; blank uses 60.' },
    { key: 'expire', label: 'Expire (seconds)', kind: 'number', min: 1, max: 10800, placeholder: '3600', showIf: { key: 'priority', equals: '2' }, help: 'How long it keeps repeating. At most 10800 (3 hours); blank uses 3600.' },
  ],
  gotify: [
    { key: 'server_url', label: 'Server URL', kind: 'url', lanUrl: true, required: true, placeholder: 'https://gotify.example.com', help: 'A server on your LAN may use http://.' },
    { key: 'token', label: 'Application Token', kind: 'secret', required: true, help: 'Sent in the X-Gotify-Key header, never in the URL. Stored encrypted.' },
    { key: 'priority', label: 'Priority', kind: 'number', min: 0, max: 10, placeholder: 'Automatic', help: '0–10. Blank sends failures at 8, warnings at 5, tests at 4 and successes at 2.' },
  ],
  slack: [
    {
      key: 'webhook_url', label: 'Webhook URL', kind: 'secret', required: true,
      placeholder: 'https://hooks.slack.com/services/…',
      help: 'Create an incoming webhook in your Slack app (Features → Incoming Webhooks). Stored encrypted.',
    },
  ],
  telegram: [
    { key: 'token', label: 'Bot Token', kind: 'secret', required: true, placeholder: '123456:ABC…', help: 'From @BotFather. Stored encrypted.' },
    { key: 'chat_id', label: 'Chat ID', required: true, placeholder: '-1001234567890', help: 'A numeric chat ID, or @channelname for a public channel. Add the bot to the chat first.' },
    { key: 'message_thread_id', label: 'Topic ID', kind: 'number', min: 1, placeholder: 'Optional', help: 'For a forum group: the topic to post in. Leave blank for the main chat.' },
  ],
  webhook: [
    {
      key: 'webhook_url', label: 'URL', kind: 'secret', required: true, lanUrl: true,
      placeholder: 'https://automation.example.com/webhook/…',
      help: 'Vault POSTs a JSON event here. A receiver on your LAN may use http://. Stored encrypted, because URLs often contain a token.',
    },
    { key: 'auth_header', label: 'Authorization Header', kind: 'secret', placeholder: 'Bearer …', help: 'Optional. Sent as the Authorization header. Stored encrypted.' },
    {
      key: 'secret', label: 'Signing Secret', kind: 'secret',
      help: 'Optional, at least 16 characters. Vault adds X-Vault-Signature-256: sha256=<HMAC-SHA256 of the body>. Stored encrypted.',
    },
  ],
  email: [
    { key: 'host', label: 'SMTP Server', required: true, placeholder: 'smtp.example.com', help: 'A host name or IP address, without smtp:// or a port.' },
    {
      key: 'tls_mode', label: 'Encryption', kind: 'select',
      options: [
        { value: 'starttls', label: 'STARTTLS (recommended)' },
        { value: 'smtps', label: 'SMTPS (TLS from the start)' },
        { value: 'none', label: 'None (local network relay only)' },
      ],
      warn: { value: 'none', text: 'Mail is sent unencrypted. Vault allows this only to a relay on your private network, and never with a password.' },
    },
    { key: 'port', label: 'Port', kind: 'number', min: 1, max: 65535, placeholder: '587', help: 'Leave blank for the standard port: 587 for STARTTLS, 465 for SMTPS, 25 for None.' },
    { key: 'username', label: 'Username', placeholder: 'vault@example.com', help: 'Leave blank if the server doesn’t need a login.' },
    { key: 'password', label: 'Password', kind: 'secret', help: 'An app password if your provider offers one. Stored encrypted.' },
    { key: 'from', label: 'From', required: true, placeholder: 'Vault <vault@example.com>' },
    { key: 'to', label: 'To', required: true, placeholder: 'you@example.com, partner@example.com', help: 'Up to 10 addresses, separated by commas.' },
  ],
}

/** Cross-field rules a provider's form checks before sending. */
const PROVIDER_CHECKS = {
  /** @param {Record<string, any>} c */
  ntfy: (c) => {
    if (filled(c.token) && (filled(c.username) || filled(c.password))) return { key: 'token', message: 'Use an access token or a username and password, not both.' }
    if (filled(c.username) !== filled(c.password)) return { key: filled(c.username) ? 'password' : 'username', message: 'Enter both a username and a password, or neither.' }
    return null
  },
  /** @param {Record<string, any>} c */
  webhook: (c) => {
    const s = String(c.secret ?? '')
    if (filled(s) && s !== REDACTION_MARKER && s.trim().length < 16) return { key: 'secret', message: 'Signing Secret must be at least 16 characters.' }
    return null
  },
}

/** @param {unknown} v */
function filled(v) {
  return String(v ?? '').trim() !== ''
}

/**
 * The provider fields shown for a form's current settings.
 * @param {{ type: string, config: Record<string, any> }} form
 */
export function visibleFields(form) {
  return (PROVIDER_FIELDS[form.type] || []).filter((f) => !f.showIf || String(form.config?.[f.showIf.key] ?? '') === f.showIf.equals)
}

/**
 * The first setting the server would refuse, as { key, message }, or null.
 * The server validates again; this lets the form say so before sending.
 * @param {{ type: string, config: Record<string, any> }} form
 */
export function formProblem(form) {
  for (const f of visibleFields(form)) {
    const raw = String(form.config?.[f.key] ?? '').trim()
    if (raw === '' || raw === REDACTION_MARKER) continue
    if (f.kind === 'number') {
      // Only plain digits: Number() would also take '1e2' or '0x40', which
      // the server refuses.
      const n = /^-?\d+$/.test(raw) ? Number(raw) : NaN
      const lo = f.min ?? -Infinity
      const hi = f.max ?? Infinity
      if (!Number.isInteger(n) || n < lo || n > hi) {
        const range = f.max == null ? `${f.min} or more` : `from ${f.min} to ${f.max}`
        return { key: f.key, message: `${f.label} must be a whole number ${range}.` }
      }
    }
    if ((f.kind === 'url' || f.lanUrl) && !/^https?:\/\/[^/\s]/i.test(raw)) {
      return { key: f.key, message: `${f.label} must start with http:// or https://.` }
    }
  }
  return PROVIDER_CHECKS[form.type]?.(form.config || {}) || null
}

/**
 * Destination fields that use plain http://, for the unencrypted-LAN
 * warning. A masked URL can't be read, so the saved channel's own warning
 * stands in for it until the URL is retyped.
 * @param {{ type: string, config: Record<string, any>, warnings?: string[] }} form
 */
export function plaintextFields(form) {
  return visibleFields(form)
    .filter((f) => f.lanUrl)
    .filter((f) => {
      const v = String(form.config?.[f.key] ?? '').trim()
      if (v === REDACTION_MARKER) return (form.warnings || []).includes('plaintext_lan')
      return /^http:\/\//i.test(v)
    })
    .map((f) => f.key)
}

/** Severity floor choices for Anomaly alerts on one channel. */
export const SEVERITY_OPTIONS = [
  { value: '', label: 'Use the global and Job settings' },
  { value: 'info', label: 'Info and above' },
  { value: 'warning', label: 'Warning and above' },
  { value: 'critical', label: 'Critical only' },
]

/**
 * A blank form for a new channel of the given type, subscribed to every event
 * except the opt-in ones (drill.success).
 * @param {string} type
 * @param {{ key: string, opt_in?: boolean }[]} events
 */
export function blankChannel(type, events) {
  /** @type {Record<string, string>} */
  const config = {}
  for (const f of PROVIDER_FIELDS[type] || []) config[f.key] = f.kind === 'select' ? f.options?.[0]?.value ?? '' : ''
  return { id: null, name: '', type, enabled: true, builtin: false, events: events.filter((e) => !e.opt_in).map((e) => e.key), min_anomaly_severity: '', config }
}

/**
 * An editable copy of a saved channel. Masked secrets stay as the marker so
 * the server keeps the stored value.
 * @param {Record<string, any>} ch
 */
export function editableChannel(ch) {
  /** @type {Record<string, string>} */
  const config = {}
  for (const f of PROVIDER_FIELDS[ch.type] || []) {
    const v = ch.config?.[f.key]
    config[f.key] = v == null ? (f.kind === 'select' ? f.options?.[0]?.value ?? '' : '') : String(v)
  }
  return {
    id: ch.id, name: ch.name, type: ch.type, enabled: ch.enabled, builtin: ch.builtin,
    events: [...(ch.events || [])], min_anomaly_severity: ch.min_anomaly_severity || '', config,
    warnings: [...(ch.warnings || [])],
  }
}

/**
 * The request body for a create, update or draft test. Blank optional
 * settings are left out.
 * @param {ReturnType<typeof editableChannel>} form
 */
export function channelPayload(form) {
  /** @type {Record<string, string>} */
  const config = {}
  const shown = new Set(visibleFields(form).map((f) => f.key))
  const known = new Set((PROVIDER_FIELDS[form.type] || []).map((f) => f.key))
  for (const [k, v] of Object.entries(form.config || {})) {
    const s = String(v ?? '').trim()
    // Settings hidden by another choice (Pushover retry without Emergency)
    // are left out, so the server never sees a stale value.
    if (s !== '' && (shown.has(k) || !known.has(k))) config[k] = s
  }
  /** @type {Record<string, any>} */
  const body = {
    name: form.name.trim(), type: form.type, enabled: form.enabled,
    events: form.events, min_anomaly_severity: form.min_anomaly_severity, config,
  }
  if (form.id != null) body.id = form.id
  return body
}

/**
 * The first missing required setting, or '' when the form can be sent.
 * @param {ReturnType<typeof editableChannel>} form
 */
export function missingField(form) {
  if (!form.builtin && !form.name.trim()) return 'Name'
  for (const f of visibleFields(form)) {
    if (f.required && !String(form.config?.[f.key] ?? '').trim()) return f.label
  }
  return ''
}

/**
 * Human text for a channel's last delivery.
 * @param {{ last_error?: string, last_error_at?: string|null, last_sent_at?: string|null }} ch
 * @param {(d: string) => string} fmt
 */
export function deliveryStatus(ch, fmt) {
  const sent = ch.last_sent_at ? Date.parse(ch.last_sent_at) : 0
  const failed = ch.last_error_at ? Date.parse(ch.last_error_at) : 0
  if (ch.last_error && failed >= sent) return { kind: 'error', text: `Last delivery failed ${fmt(ch.last_error_at)}: ${ch.last_error}` }
  if (sent) return { kind: 'ok', text: `Last sent ${fmt(ch.last_sent_at)}` }
  return { kind: 'none', text: 'Nothing sent yet' }
}
