import type { Page } from '@playwright/test';

/** One interactive control whose effective target is smaller than the minimum. */
export interface SmallTarget {
  name: string;
  width: number;
  height: number;
}

/**
 * Lists visible interactive controls whose effective target is under `min` px
 * on either side (WCAG 2.5.8 Target Size, Minimum; #530, #891).
 *
 * The effective target is the control's border box, grown by:
 * - an absolutely positioned ::before/::after layer on the control, such as
 *   `.hit-target-touch` on a coarse pointer, and
 * - the <label> elements of a form control, since a tap on a label activates it.
 *
 * Exemptions, kept narrow:
 * - the skip link while it is visually hidden (`.sr-only`, shown on focus), and
 * - inline links in a sentence: an inline <a> whose block parent has other text,
 *   so its height is set by the line-height of that text.
 * Everything else counts, the spacing exception included: a small control must
 * grow its own target rather than rely on the space around it.
 */
export async function smallTargets(page: Page, min = 24): Promise<SmallTarget[]> {
  return page.evaluate((min) => {
    const SELECTOR = [
      'a[href]',
      'button',
      'input:not([type="hidden"])',
      'select',
      'textarea',
      'summary',
      '[role="button"]',
      '[role="link"]',
      '[role="switch"]',
      '[role="checkbox"]',
      '[role="radio"]',
      '[role="tab"]',
      '[role="menuitem"]',
      '[role="option"]',
      '[tabindex]:not([tabindex="-1"])',
    ].join(',');

    type Box = { left: number; top: number; right: number; bottom: number };
    const union = (a: Box, b: Box): Box => ({
      left: Math.min(a.left, b.left),
      top: Math.min(a.top, b.top),
      right: Math.max(a.right, b.right),
      bottom: Math.max(a.bottom, b.bottom),
    });
    const boxOf = (el: Element): Box => {
      const r = el.getBoundingClientRect();
      return { left: r.left, top: r.top, right: r.right, bottom: r.bottom };
    };

    /**
     * The box of an absolutely positioned pseudo-element on `el`, if any. Its
     * containing block is `el` when `el` is positioned, otherwise the nearest
     * positioned ancestor (a stretched-link ::after covering a whole row).
     */
    function pseudoBox(el: HTMLElement, which: '::before' | '::after'): Box | null {
      const s = getComputedStyle(el, which);
      if (s.content === 'none' || s.content === 'normal' || s.display === 'none') return null;
      if (s.position !== 'absolute') return null;
      const cb = getComputedStyle(el).position === 'static' ? (el.offsetParent as HTMLElement | null) : el;
      if (!cb) return null;
      const width = parseFloat(s.width);
      const height = parseFloat(s.height);
      const left = parseFloat(s.left);
      const top = parseFloat(s.top);
      if (![width, height, left, top].every(Number.isFinite)) return null;
      const m = s.transform === 'none' ? new DOMMatrix() : new DOMMatrix(s.transform);
      const origin = cb.getBoundingClientRect();
      const x = origin.left + cb.clientLeft + left + m.e;
      const y = origin.top + cb.clientTop + top + m.f;
      return { left: x, top: y, right: x + width, bottom: y + height };
    }

    function hidden(el: HTMLElement): boolean {
      if (el.closest('[aria-hidden="true"], [inert]')) return true;
      if (!el.getClientRects().length) return true;
      const s = getComputedStyle(el);
      return s.visibility === 'hidden' || s.display === 'none';
    }

    function inlineLinkInSentence(el: HTMLElement): boolean {
      if (el.tagName !== 'A' || getComputedStyle(el).display !== 'inline') return false;
      let block = el.parentElement;
      while (block && getComputedStyle(block).display.startsWith('inline')) block = block.parentElement;
      if (!block) return false;
      const own = (el.textContent ?? '').trim();
      const all = (block.textContent ?? '').replace(/\s+/g, ' ').trim();
      return all.length > own.length;
    }

    const name = (el: HTMLElement) =>
      el.getAttribute('aria-label') ||
      (el as HTMLInputElement).labels?.[0]?.textContent?.trim() ||
      el.textContent?.replace(/\s+/g, ' ').trim() ||
      el.getAttribute('title') ||
      el.id ||
      el.tagName.toLowerCase();

    const out: { name: string; width: number; height: number }[] = [];
    for (const node of document.querySelectorAll(SELECTOR)) {
      const el = node as HTMLElement;
      if (hidden(el)) continue;
      // The skip link is visually hidden until it takes focus.
      if (el.matches('a.sr-only[href="#main-content"]')) continue;
      if (inlineLinkInSentence(el)) continue;

      // A form control is tapped through its labels too, such as the label
      // around a visually hidden switch input.
      const labels = [...((el as HTMLInputElement).labels ?? [])].filter((l) => !hidden(l));
      let box = boxOf(el);
      for (const which of ['::before', '::after'] as const) {
        const p = pseudoBox(el, which);
        if (p) box = union(box, p);
      }
      for (const label of labels) {
        box = union(box, boxOf(label));
        for (const which of ['::before', '::after'] as const) {
          const p = pseudoBox(label, which);
          if (p) box = union(box, p);
        }
      }
      const width = Math.round(box.right - box.left);
      const height = Math.round(box.bottom - box.top);
      if (width < min || height < min) out.push({ name: name(el).slice(0, 80), width, height });
    }
    return out;
  }, min);
}
