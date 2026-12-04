/**
 * Original 16x16 grid pixel-art console icons for the Retro theme (#618).
 * Rendered only when the Retro style is active via RetroPixelIcon.svelte.
 * Each entry is an array of [x, y, width, height] integer rects on a 16x16 grid.
 */

export const RETRO_BRAND_ICON = [
  [3, 1, 10, 2],
  [2, 3, 2, 7],
  [12, 3, 2, 7],
  [4, 10, 2, 2],
  [10, 10, 2, 2],
  [6, 12, 4, 2],
  [7, 14, 2, 1],
  [6, 5, 4, 2],
  [7, 7, 2, 3],
]

/** @type {Record<string, Array<[number, number, number, number]>>} */
export const RETRO_NAV_ICONS = {
  // Dashboard: 4-tile console grid
  '/': [
    [2, 2, 5, 5],
    [9, 2, 5, 5],
    [2, 9, 5, 5],
    [9, 9, 5, 5],
  ],
  // Jobs: pixel play-tape / checklist
  '/jobs': [
    [2, 2, 12, 2],
    [2, 4, 2, 10],
    [12, 4, 2, 10],
    [4, 12, 8, 2],
    [6, 6, 2, 4],
    [8, 7, 2, 2],
  ],
  // Storage: stacked disk array
  '/storage': [
    [2, 2, 12, 4],
    [2, 7, 12, 3],
    [2, 11, 12, 3],
    [11, 3, 2, 2],
    [11, 8, 2, 1],
    [11, 12, 2, 1],
  ],
  // Restore: stepped rewind arrow
  '/restore': [
    [7, 2, 2, 2],
    [5, 4, 2, 2],
    [3, 6, 10, 2],
    [5, 8, 2, 2],
    [7, 10, 2, 2],
    [11, 8, 2, 5],
    [5, 12, 6, 2],
  ],
  // History: pixel clock
  '/history': [
    [5, 2, 6, 2],
    [3, 4, 2, 2],
    [11, 4, 2, 2],
    [2, 6, 2, 4],
    [12, 6, 2, 4],
    [3, 10, 2, 2],
    [11, 10, 2, 2],
    [5, 12, 6, 2],
    [7, 5, 2, 4],
    [9, 8, 2, 2],
  ],
  // Recovery: pixel shield with check
  '/recovery': [
    [3, 2, 10, 2],
    [2, 4, 2, 6],
    [12, 4, 2, 6],
    [4, 10, 2, 2],
    [10, 10, 2, 2],
    [6, 12, 4, 2],
    [5, 7, 2, 2],
    [7, 9, 2, 1],
    [9, 6, 2, 3],
  ],
  // Replication: twin sync arrows
  '/replication': [
    [2, 4, 10, 2],
    [10, 2, 2, 2],
    [12, 4, 2, 2],
    [10, 6, 2, 2],
    [4, 10, 10, 2],
    [2, 10, 2, 2],
    [4, 8, 2, 2],
    [4, 12, 2, 2],
  ],
  // Anomalies: pixel alert triangle
  '/anomalies': [
    [7, 2, 2, 2],
    [6, 4, 4, 2],
    [5, 6, 6, 2],
    [4, 8, 8, 2],
    [3, 10, 10, 2],
    [2, 12, 12, 2],
  ],
  // Logs: CRT terminal prompt >_
  '/logs': [
    [1, 2, 14, 2],
    [1, 4, 2, 10],
    [13, 4, 2, 10],
    [3, 12, 10, 2],
    [4, 6, 2, 1],
    [6, 7, 2, 2],
    [4, 9, 2, 1],
    [8, 9, 4, 1],
  ],
  // Settings: pixel gear
  '/settings': [
    [6, 1, 4, 2],
    [6, 13, 4, 2],
    [1, 6, 2, 4],
    [13, 6, 2, 4],
    [3, 3, 2, 2],
    [11, 3, 2, 2],
    [3, 11, 2, 2],
    [11, 11, 2, 2],
    [4, 4, 8, 2],
    [4, 10, 8, 2],
    [4, 6, 2, 4],
    [10, 6, 2, 4],
  ],
}
