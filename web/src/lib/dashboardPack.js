// Dashboard tile packing (#920).
//
// Places tiles on the 12-column grid in their saved order, the gridstack/Datadog
// model rather than masonry. A tile only starts at a column that is a multiple of
// its width (3 → 1/4/7/10, 4 → 1/5/9, 6 → 1/7, 12 → 1), so a 6-wide tile can't
// land in the middle half and leave a strip empty on either side. When two slots
// are within TIE_ROWS of each other the leftmost wins, so reading order stays
// left to right.
//
// When a tile is placed below a hole, the tile above the hole stretches down to
// meet it, so no column strip is left empty beside a taller neighbour.

/** Slots whose tops differ by at most this many rows count as level (32px at 4px rows). */
export const TIE_ROWS = 8

/**
 * @param {{ id: string, w: number, h: number }[]} tiles - in display order;
 *   `w` is the width in columns, `h` the measured height in grid rows.
 * @param {number} [cols=12]
 * @returns {Record<string, { col: number, row: number, span: number }>} 1-based
 *   grid placement; `span` may exceed `h` when the tile was stretched.
 */
export function packTiles(tiles, cols = 12) {
  const bottom = new Array(cols).fill(0) // filled height (rows) per column
  const owner = new Array(cols).fill(null) // last tile placed in each column
  const placed = {} // id -> { x, w, y, span }

  for (const t of tiles) {
    const w = Math.max(1, Math.min(cols, t.w))
    const span = Math.max(1, t.h)
    const tops = []
    for (let x = 0; x + w <= cols; x += w) tops.push({ x, y: Math.max(...bottom.slice(x, x + w)) })
    const lowest = Math.min(...tops.map((s) => s.y))
    const { x, y } = tops.find((s) => s.y <= lowest + TIE_ROWS)

    // Stretch each tile left above a hole down to this one. Only a tile that is
    // still the last in every one of its columns, all inside this tile's range,
    // can stretch without covering another tile or a slot a later tile could use.
    for (let c = x; c < x + w; c++) {
      const above = owner[c] && placed[owner[c]]
      if (!above || bottom[c] >= y || above.x < x || above.x + above.w > x + w) continue
      if (owner.slice(above.x, above.x + above.w).some((id) => id !== owner[c])) continue
      above.span = y - above.y
      bottom.fill(y, above.x, above.x + above.w)
    }

    placed[t.id] = { x, w, y, span }
    bottom.fill(y + span, x, x + w)
    owner.fill(t.id, x, x + w)
  }

  const pos = {}
  for (const [id, p] of Object.entries(placed)) pos[id] = { col: p.x + 1, row: p.y + 1, span: p.span }
  return pos
}
