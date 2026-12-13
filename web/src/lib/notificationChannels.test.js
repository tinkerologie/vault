import { describe, expect, it } from 'vitest'
import { blankChannel, editableChannel, channelPayload, missingField, deliveryStatus, formProblem, plaintextFields, visibleFields, PROVIDER_FIELDS, REDACTION_MARKER } from './notificationChannels.js'

const events = [{ key: 'backup.failure' }, { key: 'anomaly' }]

describe('notification channel forms', () => {
  it('starts a new Discord channel on every event with Mention On defaulted', () => {
    const f = blankChannel('discord', events)
    expect(f.events).toEqual(['backup.failure', 'anomaly'])
    expect(f.config).toEqual({ webhook_url: '', bot_username: '', bot_avatar_url: '', mention_role_id: '', mention_on: 'never' })
    expect(missingField(f)).toBe('Name')
    f.name = 'Ops'
    expect(missingField(f)).toBe('Webhook URL')
  })

  it('leaves opt-in events such as drill.success off a new channel (#795)', () => {
    const f = blankChannel('ntfy', [{ key: 'drill.failure' }, { key: 'drill.success', opt_in: true }, { key: 'anomaly' }])
    expect(f.events).toEqual(['drill.failure', 'anomaly'])
  })

  it('round-trips a masked secret and drops blank optional settings', () => {
    const f = editableChannel({ id: 7, name: 'Ops', type: 'discord', enabled: true, builtin: false, events: ['anomaly'], config: { webhook_url: REDACTION_MARKER, mention_on: 'failure' } })
    expect(missingField(f)).toBe('')
    f.name = ' Ops 2 '
    expect(channelPayload(f)).toEqual({
      id: 7, name: 'Ops 2', type: 'discord', enabled: true, events: ['anomaly'], min_anomaly_severity: '',
      config: { webhook_url: REDACTION_MARKER, mention_on: 'failure' },
    })
  })

  it('needs no settings for the built-in Unraid channel', () => {
    const f = editableChannel({ id: 1, name: 'Unraid', type: 'unraid', enabled: false, builtin: true, config: {} })
    expect(missingField(f)).toBe('')
    expect(channelPayload(f).config).toEqual({})
    expect(blankChannel('unknown', []).config).toEqual({})
  })

  it('reports the newest delivery outcome', () => {
    const fmt = (d) => d.slice(0, 10)
    expect(deliveryStatus({}, fmt)).toEqual({ kind: 'none', text: 'Nothing sent yet' })
    expect(deliveryStatus({ last_sent_at: '2026-12-02T00:00:00Z', last_error: 'HTTP 404', last_error_at: '2026-12-01T00:00:00Z' }, fmt).kind).toBe('ok')
    expect(deliveryStatus({ last_sent_at: '2026-12-01T00:00:00Z', last_error: 'HTTP 404', last_error_at: '2026-12-02T00:00:00Z' }, fmt))
      .toEqual({ kind: 'error', text: 'Last delivery failed 2026-12-02: HTTP 404' })
  })
})

describe('HTTP push provider forms (#786)', () => {
  it('describes every push provider', () => {
    for (const type of ['ntfy', 'pushover', 'gotify', 'slack', 'telegram', 'webhook']) {
      expect(PROVIDER_FIELDS[type]?.length, type).toBeGreaterThan(0)
    }
    expect(PROVIDER_FIELDS.webhook.find((f) => f.key === 'webhook_url').kind).toBe('secret')
  })

  it('requires each provider’s essentials', () => {
    const f = blankChannel('telegram', events)
    f.name = 'Phone'
    expect(missingField(f)).toBe('Bot Token')
    f.config.token = '1:abc'
    expect(missingField(f)).toBe('Chat ID')
    f.config.chat_id = '-100'
    expect(missingField(f)).toBe('')
  })

  it('shows Pushover retry and expire only for emergency priority and sends them only then', () => {
    const f = blankChannel('pushover', events)
    Object.assign(f, { name: 'P' })
    Object.assign(f.config, { token: 't', user_key: 'u', retry: '45', expire: '600' })
    expect(visibleFields(f).map((x) => x.key)).not.toContain('retry')
    expect(channelPayload(f).config).not.toHaveProperty('retry')
    f.config.priority = '2'
    expect(visibleFields(f).map((x) => x.key)).toEqual(expect.arrayContaining(['retry', 'expire']))
    expect(channelPayload(f).config).toMatchObject({ priority: '2', retry: '45', expire: '600' })
  })

  it('checks number ranges, URLs and ntfy credentials before sending', () => {
    const p = blankChannel('pushover', events)
    Object.assign(p.config, { token: 't', user_key: 'u', priority: '2', retry: 10 })
    expect(formProblem(p)).toEqual({ key: 'retry', message: 'Retry (seconds) must be a whole number from 30 to 10800.' })
    p.config.retry = 30
    p.config.expire = '10801'
    expect(formProblem(p)?.key).toBe('expire')
    p.config.expire = ''
    expect(formProblem(p)).toBeNull()

    // Text that is not a whole number is reported, never silently dropped.
    for (const bad of ['6o', '1e2', '2.5', '-', '0x40']) {
      p.config.retry = bad
      expect(formProblem(p)?.key, bad).toBe('retry')
    }
    p.config.retry = ' 45 '
    expect(formProblem(p)).toBeNull()

    // The Email port (#787) gets the same check.
    const e = blankChannel('email', events)
    e.config.port = '58x'
    expect(formProblem(e)).toEqual({ key: 'port', message: 'Port must be a whole number from 1 to 65535.' })
    e.config.port = '2525'
    expect(formProblem(e)).toBeNull()

    const g = blankChannel('gotify', events)
    Object.assign(g.config, { server_url: 'gotify.lan', token: 'x' })
    expect(formProblem(g)).toEqual({ key: 'server_url', message: 'Server URL must start with http:// or https://.' })
    g.config.server_url = 'http://gotify.lan'
    expect(formProblem(g)).toBeNull()

    const n = blankChannel('ntfy', events)
    Object.assign(n.config, { topic: 'vault', token: 'tk_1', username: 'u', password: 'p' })
    expect(formProblem(n)?.key).toBe('token')
    n.config.token = ''
    n.config.password = ''
    expect(formProblem(n)?.key).toBe('password')

    const w = blankChannel('webhook', events)
    Object.assign(w.config, { webhook_url: REDACTION_MARKER, secret: 'short' })
    expect(formProblem(w)?.key).toBe('secret')
    w.config.secret = REDACTION_MARKER
    expect(formProblem(w)).toBeNull()
  })

  it('flags plain http:// destinations for the LAN warning', () => {
    const n = blankChannel('ntfy', events)
    expect(plaintextFields(n)).toEqual([])
    n.config.server_url = 'HTTP://192.168.1.5'
    expect(plaintextFields(n)).toEqual(['server_url'])
    // A masked URL can't be read, so the saved channel's server warning counts.
    const w = editableChannel({ id: 3, name: 'H', type: 'webhook', enabled: true, builtin: false, config: { webhook_url: REDACTION_MARKER }, warnings: ['plaintext_lan'] })
    expect(plaintextFields(w)).toEqual(['webhook_url'])
    w.config.webhook_url = 'https://n8n.lan/x'
    expect(plaintextFields(w)).toEqual([])
    // Slack and Telegram are fixed https services.
    const s = blankChannel('slack', events)
    s.config.webhook_url = 'http://hooks.slack.com/services/x'
    expect(plaintextFields(s)).toEqual([])
  })
})
