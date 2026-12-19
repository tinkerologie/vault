// Plain words for a Job Run item's raw Go error chain (#711, #919). Each known cause
// gets a one-line explanation and a next step; the raw text stays available
// behind a Details disclosure. Anything unrecognised returns null so the raw
// error is shown as before, never a guess.

// Absolute paths in an error chain, in order, without the trailing colon Go
// puts between wrapped errors.
function pathsIn(raw) {
  return [...raw.matchAll(/(\/[^\s:"']+)/g)].map((match) => match[1])
}

// The path the user configured, which comes first in the chain ("backup volume
// /var/run/docker.sock: ... open /run/docker.sock: ..."): that's what to exclude.
function specialFilePath(raw) {
  const paths = pathsIn(raw)
  return paths.find((path) => /\.sock$/.test(path)) ?? paths[0]
}

// The wording that depends on the Job Run's type, so a Restore Run is never told
// to run the backup again or to change the job's items (#919).
function runWords(runType) {
  return runType === 'restore'
    ? { again: 'run the restore again' }
    : { again: 'run the backup again' }
}

const RULES = [
  {
    // The Docker client couldn't reach the daemon: the socket is absent or
    // refuses. Placed first, as its Go chain ends in "no such file or directory"
    // or "connection refused", which would otherwise read as a missing item or
    // an unreachable destination (#919). Reading the socket as data during a
    // backup is the special-file case below, not this one.
    kind: 'docker-unavailable',
    test: /failed to connect to the docker API|Cannot connect to the Docker daemon|Is the docker daemon running|dial unix [^:\s]*docker\.sock/i,
    hint: (raw, words) => ({
      // Only the failed Docker call: other items, or this item's backup
      // before a restart failed, may have succeeded.
      cause: "Vault couldn't connect to Docker.",
      action: `Start Docker on the Unraid server (Settings → Docker), then ${words.again}.`,
    }),
  },
  {
    kind: 'special-file',
    test: /no such device or address|\.sock\b.*(?:not a regular file|unsupported file type)|is a socket|named pipe/i,
    hint(raw, words) {
      const path = specialFilePath(raw)
      const docker = /docker\.sock/.test(raw)
      return {
        cause: docker ? "The Docker socket can't be backed up." : "A socket or special file can't be backed up.",
        action: path
          ? `Exclude ${path} from this job's item, then ${words.again}.`
          : `Exclude the socket or special file from this job's item, then ${words.again}.`,
        ...(path ? { excludePath: path } : {}),
      }
    },
  },
  {
    kind: 'permission',
    test: /permission denied|operation not permitted/i,
    hint: (raw, words, restore) => restore
      ? {
          cause: "Vault wasn't allowed to write to the restore location.",
          action: `Check the permissions of the restore location, then ${words.again}.`,
        }
      : {
          cause: "Vault wasn't allowed to read this item.",
          action: `Check the file permissions or exclude the protected path, then ${words.again}.`,
        },
  },
  {
    kind: 'no-space',
    test: /no space left on device|disk quota exceeded/i,
    hint: (raw, words, restore) => restore
      ? {
          cause: 'The restore location or staging area ran out of space.',
          action: `Free up space at the restore location, then ${words.again}.`,
        }
      : {
          cause: 'The destination or staging area ran out of space.',
          action: `Free up space or lower retention on the destination, then ${words.again}.`,
        },
  },
  {
    kind: 'unreachable',
    test: /connection refused|no route to host|host is unreachable|network is unreachable|i\/o timeout|connection timed out|connection reset/i,
    hint: () => ({
      cause: "Vault couldn't reach the destination.",
      action: 'Check that the storage server is online and reachable, then test it on the Storage page.',
    }),
  },
  {
    kind: 'missing',
    test: /no such file or directory|\bnot found\b|does not exist/i,
    hint: (raw, words, restore) => restore
      ? {
          cause: 'Something the restore needs no longer exists.',
          action: `Check that the Restore Point and the restore location are still there, then ${words.again}.`,
        }
      : {
          cause: 'The item no longer exists where the job expects it.',
          action: "Check whether it was moved or removed, and update the job's items.",
        },
  },
]

/**
 * @param {string | null | undefined} raw The item's raw error text.
 * @param {{ runType?: string }} [options] The Job Run's type: 'backup' (default) or 'restore'.
 * @returns {{ kind: string, cause: string, action: string, excludePath?: string } | null}
 */
export function errorHint(raw, { runType = 'backup' } = {}) {
  const text = String(raw ?? '')
  if (!text.trim()) return null
  const rule = RULES.find((candidate) => candidate.test.test(text))
  return rule ? { kind: rule.kind, ...rule.hint(text, runWords(runType), runType === 'restore') } : null
}

function itemFailed(item) {
  return item?.status === 'failed' || item?.status === 'error'
}

/**
 * Groups a Job Run's failed items by cause, so a run whose items all failed for
 * one reason can say it once (#919). Items share a group when they have the
 * same hint (and, for sockets, the same path to exclude), or, without a hint,
 * the same raw error.
 *
 * @param {unknown} items The run's per-item results (parsed run.log).
 * @param {string} [runType] 'backup' or 'restore'.
 * @returns {{ failed: number, total: number, groups: Array<{ hint: ReturnType<typeof errorHint>, count: number, items: any[], errors: string[] }> } | null}
 */
export function summarizeItemFailures(items, runType = 'backup') {
  if (!Array.isArray(items)) return null
  const failed = items.filter(itemFailed)
  if (failed.length === 0) return null
  /** @type {Map<string, { hint: ReturnType<typeof errorHint>, count: number, items: any[], errors: string[] }>} */
  const groups = new Map()
  for (const item of failed) {
    const raw = typeof item.error === 'string' ? item.error : ''
    const hint = errorHint(raw, { runType })
    const key = hint ? `hint:${hint.kind}:${hint.excludePath ?? ''}` : `raw:${raw}`
    let group = groups.get(key)
    if (!group) {
      group = { hint, count: 0, items: [], errors: [] }
      groups.set(key, group)
    }
    group.count++
    group.items.push(item)
    if (raw && !group.errors.includes(raw)) group.errors.push(raw)
  }
  return { failed: failed.length, total: items.length, groups: [...groups.values()] }
}
