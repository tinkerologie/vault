import { describe, expect, it } from 'vitest'
import { blankChannel, editableChannel, channelPayload, missingField, deliveryStatus, REDACTION_MARKER } from './notificationChannels.js'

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
