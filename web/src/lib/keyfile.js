// The keyfile of a Destination that encrypts what it stores (#1126).

/** Mirrors deststore.HasKeyfile. The config comes with the key masked. */
export function hasKeyfile(dest) {
  if (dest?.supports?.keyfile_encryption !== true) return false
  let config = dest.config
  if (typeof config === 'string') {
    try { config = JSON.parse(config) } catch { return false }
  }
  return !!config?.encryption_key
}

/**
 * What the form can say about a keyfile before the daemon opens it.
 *
 * @param {string} text the content of the file
 * @returns {{ fingerprint: string, passphrase: boolean } | null} null when it is no PBS keyfile
 */
export function readKeyfile(text) {
  let file
  try { file = JSON.parse(text) } catch { return null }
  if (typeof file?.data !== 'string' || !('kdf' in file)) return null
  return { fingerprint: typeof file.fingerprint === 'string' ? file.fingerprint : '', passphrase: !!file.kdf }
}
