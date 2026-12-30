// The two choices of a Proxmox Backup Server destination (#1130). The daemon
// reads them from the fields that are set, so the form keeps the fields of the
// other choice to itself.

/** The choices that a saved config stands for. */
export function pbsChoices(config) {
  return {
    login: config.username ? 'password' : 'token',
    check: config.insecure_skip_verify ? 'none' : config.ca_cert ? 'ca' : 'fingerprint',
  }
}

/** config with only the fields of the selected choices. */
export function pbsConfig(config, { login, check }) {
  const { token_id, token_secret, username, password, fingerprint, ca_cert, insecure_skip_verify: _, ...rest } = config
  return {
    ...rest,
    ...(login === 'password' ? { username: username ?? '', password: password ?? '' } : { token_id: token_id ?? '', token_secret: token_secret ?? '' }),
    ...(check === 'none' ? { insecure_skip_verify: true } : check === 'ca' ? { ca_cert: ca_cert ?? '' } : { fingerprint: fingerprint ?? '' }),
  }
}

/** The name that owns the backup groups of config. */
export const pbsLogin = (config) => (config.username || config.token_id || '').trim()

/** Whether login `to` cannot use what `from` stored. A user can use what its own tokens made. */
export const pbsOwnerChanged = (from, to) => from !== to && !(to && !to.includes('!') && from.startsWith(`${to}!`))

/**
 * What decides where a saved secret goes. internal/credentials refuses to send
 * it to another server; the form asks for it again before that.
 */
export const pbsServer = (c) => JSON.stringify([
  (c.host ?? '').trim().toLowerCase(), Number(c.port) || 8007, (c.datastore ?? '').trim(), (c.username ?? '').trim(),
  (c.fingerprint ?? '').trim().replaceAll(':', '').toLowerCase(), (c.ca_cert ?? '').replaceAll('\r\n', '\n').trim(), !!c.insecure_skip_verify,
])
