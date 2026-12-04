---
name: Vault
description: Backup and restore for Unraid; calm until it matters.
colors:
  guardian-amber: "#b85c00"
  guardian-amber-deep: "#9c4d00"
  amber-ink: "#9c4d00"
  on-amber: "#ffffff"
  surface: "#f4f5f7"
  surface-raised: "#ffffff"
  surface-sunken: "#eef0f4"
  surface-hover: "#e2e6ed"
  surface-strong: "#94a3b8"
  border: "#e2e6ed"
  border-hover: "#cbd5e1"
  ink: "#0f172a"
  ink-muted: "#475569"
  ink-dim: "#5b6677"
  status-success: "#166534"
  status-danger: "#991b1b"
  status-warning: "#92400e"
  status-info: "#1d4ed8"
  night-surface: "#0f172a"
  night-surface-raised: "#1e293b"
  night-surface-sunken: "#283548"
  night-ink: "#f8fafc"
  night-ink-muted: "#cbd5e1"
  night-ink-dim: "#94a3b8"
  night-success: "#4ade80"
  night-danger: "#fca5a5"
  night-warning: "#fbbf24"
  night-info: "#93c5fd"
typography:
  headline:
    fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif"
    fontSize: "1.5rem"
    fontWeight: 700
    lineHeight: "2rem"
  title:
    fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif"
    fontSize: "1.125rem"
    fontWeight: 600
    lineHeight: "1.75rem"
  body:
    fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif"
    fontSize: "0.875rem"
    fontWeight: 400
    lineHeight: "1.25rem"
  label:
    fontFamily: "-apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif"
    fontSize: "0.75rem"
    fontWeight: 500
    lineHeight: "1rem"
  mono:
    fontFamily: "ui-monospace, 'SF Mono', 'Cascadia Code', 'Fira Code', Consolas, monospace"
    fontSize: "0.75rem"
    fontWeight: 400
    lineHeight: "1rem"
rounded:
  control: "8px"
  container: "12px"
  pill: "9999px"
spacing:
  xs: "4px"
  sm: "8px"
  md: "16px"
  lg: "24px"
  xl: "32px"
components:
  button-primary:
    backgroundColor: "{colors.guardian-amber}"
    textColor: "{colors.on-amber}"
    typography: "{typography.label}"
    rounded: "{rounded.control}"
    padding: "8px 16px"
  button-primary-hover:
    backgroundColor: "{colors.guardian-amber-deep}"
  button-secondary:
    backgroundColor: "{colors.surface-sunken}"
    textColor: "{colors.ink-muted}"
    rounded: "{rounded.control}"
    padding: "8px 16px"
  button-secondary-hover:
    backgroundColor: "{colors.surface-hover}"
    textColor: "{colors.ink}"
  button-danger:
    backgroundColor: "{colors.status-danger}"
    textColor: "{colors.surface}"
    rounded: "{rounded.control}"
    padding: "8px 16px"
  button-ghost:
    textColor: "{colors.ink-muted}"
    rounded: "{rounded.control}"
    padding: "8px 16px"
  button-ghost-hover:
    backgroundColor: "{colors.surface-sunken}"
    textColor: "{colors.ink}"
  input:
    backgroundColor: "{colors.surface-sunken}"
    textColor: "{colors.ink}"
    rounded: "{rounded.control}"
    padding: "8px 12px"
  card:
    backgroundColor: "{colors.surface-raised}"
    rounded: "{rounded.container}"
    padding: "16px"
  badge-success:
    textColor: "{colors.status-success}"
    rounded: "{rounded.pill}"
    padding: "2px 10px"
  nav-item-active:
    textColor: "{colors.amber-ink}"
    rounded: "{rounded.control}"
    padding: "10px 12px"
---

# Design System: Vault

<!-- impeccable:design-map -->

Name: Vault
Colors: primary: guardian-amber #b85c00; neutral: on-amber #ffffff; status: status-success #166534; primary: guardian-amber-deep #9c4d00; primary: amber-ink #9c4d00; neutral: surface #f4f5f7 (+22 more in the sidecar)
Fonts: -apple-system (headline, title, body, label); ui-monospace (mono)
Spacing: xs 4px, sm 8px, md 16px, lg 24px, xl 32px
Radius: control 8px, container 12px, pill 9999px
North Star: "The Quiet Guardian"
Rules:

- The Amber Means Act or Chosen Rule. Amber fills are for things the user can act on (primary buttons, Save and Apply, Run Now) and for what they have chosen (selected filters, segments, day pills and type cards, switches when on, the active page).
- The Status Speaks Twice Rule. A status colour never appears alone.
- The Unknown Is Not Green Rule. Green means verified protected.
- The Token-Only Rule. Components use only semantic tokens (`surface-*`, `text*`, `border*`, `vault*`, status, `hue-*`, `hue-*-bg`, `switch-*`).
- The 12px Floor Rule. No readable text below 12px (0.75rem), and sizes are set in rem so the browser's font-size setting still works.
- (+2 more)
  Elevation:
- Overlay: 0 25px 50px -12px rgb(0 0 0 / 0.25)
- Float: 0 10px 15px -3px rgb(0 0 0 / 0.1), 0 4px 6px -4px rgb(0 0 0 / 0.1)
- Hint: 0 1px 3px 0 rgb(0 0 0 / 0.1), 0 1px 2px -1px rgb(0 0 0 / 0.1)
  Don't:
- Don't use amber as decoration: not for headings, resting borders, icons, backgrounds or status meaning.
- Don't show green, "All clear" or a zero when data failed to load or is unknown.
- Don't add heavy shadows, gradients or glassmorphism to cards; keep card depth whisper-soft (`0 1px 2px rgb(15 23 42 / 0.04)`).
- Don't set text below 12px or in fixed pixel sizes.
- Don't use raw Tailwind palette classes or hex values in components.
- Don't use emoji as icons; use the 24px outline icon set with `aria-hidden` when decorative.
- Don't use dark text on Warm Golden Amber (`#b85c00`); pair it with crisp white (`#ffffff`, 4.60:1).
- Don't add webfonts to the Default style; the system stack is the brand's typeface.
  Map: web/src/lib/protection.js
  Map: web/src/lib/outcome-colour.js
  Map: web/src/lib/palette-contrast.test.js
  Map: web/src/lib/design-guards.test.js
  Map: tests/design-system.spec.ts
  Map: web/src/components/Switch.svelte
  Map: web/src/lib/selectable.js
  Map: web/src/lib/icons.js
  Full: .impeccable/design-full.md (read a section when you need its detail)
