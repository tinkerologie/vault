// The Logs Job filter's groups (#931). Most Job names in a long history can
// belong to Jobs that were deleted since; their lines stay in Logs and must
// stay filterable, so they are listed after the current Jobs, not hidden.

/**
 * Split the Job names found in the log history into current and deleted Jobs.
 * A name is current when its lines carry the id of a Job that exists now, so
 * a renamed Job's old name stays current and a deleted Job whose name a new
 * Job reuses stays deleted. A name whose lines carry no Job id falls back to
 * matching a current Job's name.
 * @param {string[]} names  Job names in the history, in display order
 * @param {{ id: number, name: string }[] | null | undefined} currentJobs  the
 *   Jobs that exist now; null while unknown (not loaded, or the request failed)
 * @param {Record<string, number[]>} [idsByName]  the Job ids each name's lines carry
 * @returns {{ current: string[], deleted: string[] } | null}  null when the
 *   current Jobs are unknown, so the caller shows one flat list
 */
export function groupJobNames(names, currentJobs, idsByName = {}) {
  if (!Array.isArray(currentJobs)) return null
  const liveIds = new Set(currentJobs.map((j) => Number(j.id)))
  const liveNames = new Set(currentJobs.map((j) => j.name))
  const current = []
  const deleted = []
  for (const name of names) {
    // Own keys only: a Job may be called "constructor" or "__proto__".
    const ids = (Object.hasOwn(idsByName, name) && idsByName[name]) || []
    const live = ids.length ? ids.some((id) => liveIds.has(Number(id))) : liveNames.has(name)
    ;(live ? current : deleted).push(name)
  }
  return { current, deleted }
}
