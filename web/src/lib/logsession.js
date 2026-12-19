// The Logs page's unified log store, kept for the app session (#915). Leaving
// the page disposes the store (its requests are aborted) but keeps what it
// loaded, so coming back tops it up instead of downloading the whole history
// again. No imports: the component test setup resets it between tests.

let shared = null

/**
 * The store for this visit to the Logs page.
 * @template {{ resume: (filters: object) => boolean }} S
 * @param {(filters: object) => S} create  createUnifiedLogStore
 * @param {object} filters  the page's filters, read from the URL
 * @returns {{ store: S, reuse: boolean }}  reuse: the last visit's history is
 *   still good, so catchUp() rather than load()
 */
export function openLogSession(create, filters) {
  if (!shared) {
    shared = create(filters)
    return { store: shared, reuse: false }
  }
  return { store: shared, reuse: shared.resume(filters) }
}

/** Drop the kept store, so the next visit starts from scratch. */
export function forgetLogSession() {
  shared = null
}
