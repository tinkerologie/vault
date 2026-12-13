// Notification Channel form helpers (ADR 0015). The server owns validation;
// these describe how each provider's settings are entered. A provider added
// in Go needs an entry here to be configurable from the UI.

/** The value reads return in place of a stored secret. */
export const REDACTION_MARKER = '••••••••'

/**
 * @typedef {{ key: string, label: string, kind?: 'secret' | 'url' | 'text' | 'select',
 *   required?: boolean, placeholder?: string, help?: string, inputmode?: string,
 *   options?: { value: string, label: string }[],
 *   warn?: { value: string, text: string } }} ProviderField
 */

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
    { key: 'port', label: 'Port', inputmode: 'numeric', placeholder: '587', help: 'Leave blank for the standard port: 587 for STARTTLS, 465 for SMTPS, 25 for None.' },
    { key: 'username', label: 'Username', placeholder: 'vault@example.com', help: 'Leave blank if the server doesn’t need a login.' },
    { key: 'password', label: 'Password', kind: 'secret', help: 'An app password if your provider offers one. Stored encrypted.' },
    { key: 'from', label: 'From', required: true, placeholder: 'Vault <vault@example.com>' },
    { key: 'to', label: 'To', required: true, placeholder: 'you@example.com, partner@example.com', help: 'Up to 10 addresses, separated by commas.' },
  ],
}

/** Severity floor choices for Anomaly alerts on one channel. */
export const SEVERITY_OPTIONS = [
  { value: '', label: 'Use the global and Job settings' },
  { value: 'info', label: 'Info and above' },
  { value: 'warning', label: 'Warning and above' },
  { value: 'critical', label: 'Critical only' },
]

/**
 * A blank form for a new channel of the given type, subscribed to every event.
 * @param {string} type
 * @param {{ key: string }[]} events
 */
export function blankChannel(type, events) {
  /** @type {Record<string, string>} */
  const config = {}
  for (const f of PROVIDER_FIELDS[type] || []) config[f.key] = f.kind === 'select' ? f.options?.[0]?.value ?? '' : ''
  return { id: null, name: '', type, enabled: true, builtin: false, events: events.map((e) => e.key), min_anomaly_severity: '', config }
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
  for (const [k, v] of Object.entries(form.config || {})) {
    const s = String(v ?? '').trim()
    if (s !== '') config[k] = s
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
  for (const f of PROVIDER_FIELDS[form.type] || []) {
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
