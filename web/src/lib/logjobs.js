// The Logs Job filter's groups (#931). Most Job names in a long history can
// belong to Jobs that were deleted since; their lines stay in Logs and must
// stay filterable, so they are listed after the current Jobs, not hidden.

/**
 * Split the Job names found in the log history into current and deleted Jobs.
 * @param {string[]} names  Job names in the history, in display order
 * @param {string[] | null | undefined} currentNames  names of the Jobs that
 *   exist now; null while unknown (not loaded, or the request failed)
 * @returns {{ current: string[], deleted: string[] } | null}  null when the
 *   current Jobs are unknown, so the caller shows one flat list
 */
export function groupJobNames(names, currentNames) {
  if (!Array.isArray(currentNames)) return null
  const live = new Set(currentNames)
  const current = []
  const deleted = []
  for (const name of names) (live.has(name) ? current : deleted).push(name)
  return { current, deleted }
}
