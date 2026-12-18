// One selected-card style (#710) for choice cards: backup type cards, storage
// type cards and radio cards. Selection is amber (DESIGN.md "Amber Means Act or
// Chosen"); a category hue stays on the card's icon as identity, never as the
// selection signal. The control still says it is selected with aria-pressed,
// aria-checked or a checked radio.

export const CARD_SELECTED = 'border-vault bg-vault/10'
export const CARD_IDLE = 'border-border bg-surface-3 hover:border-border-hover'

/**
 * Border and fill classes for a choice card.
 * @param {boolean} selected
 * @returns {string}
 */
export function cardClass(selected) {
  return selected ? CARD_SELECTED : CARD_IDLE
}

// A pressed display toggle (#888), such as the Logs header's Wrap, Collapse and
// Details. On is a tint and an inset border, so a passive view setting doesn't
// read as a primary action. aria-pressed still says which state it is in.
export const TOGGLE_ON = 'bg-vault/10 text-vault-text font-medium ring-1 ring-inset ring-vault/50'
export const TOGGLE_OFF = 'text-text-muted hover:text-text'

/**
 * Fill and text classes for a pressed or unpressed display toggle.
 * @param {boolean} on
 * @returns {string}
 */
export function toggleClass(on) {
  return on ? TOGGLE_ON : TOGGLE_OFF
}
