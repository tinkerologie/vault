// Shape contract helpers (#890). Mirrors shapeSkeleton in
// internal/api/handlers/contract_shapes_test.go: scalars become their JSON type
// name, arrays keep their first element, and data-keyed maps collapse to "*".

export type Skeleton = string | Skeleton[] | { [key: string]: Skeleton };

export function shapeSkeleton(value: unknown, path = '', maps: Record<string, boolean> = {}): Skeleton {
  if (value === null || value === undefined) return 'null';
  if (Array.isArray(value)) {
    if (!value.length) return [];
    return [value.map((el) => shapeSkeleton(el, `${path}[]`, maps)).reduce((a, b) => mergeShape(a, b))];
  }
  if (typeof value === 'object') {
    const obj = value as Record<string, unknown>;
    if (maps[path]) {
      const keys = Object.keys(obj).sort();
      if (!keys.length) return {};
      return { '*': keys.map((k) => shapeSkeleton(obj[k], `${path}.*`, maps)).reduce((a, b) => mergeShape(a, b)) };
    }
    const out: Record<string, Skeleton> = {};
    for (const [key, child] of Object.entries(obj)) {
      out[key] = shapeSkeleton(child, path ? `${path}.${key}` : key, maps);
    }
    return out;
  }
  if (typeof value === 'string') return 'string';
  if (typeof value === 'number') return 'number';
  if (typeof value === 'boolean') return 'boolean';
  return 'null';
}

/**
 * Merges skeleton b into a, as internal/testutil/shape.go does: objects take
 * the union of their keys, arrays merge their elements, and 'null' or an
 * empty array gives way to a recorded shape. Otherwise a wins.
 */
function mergeShape(a: Skeleton, b: Skeleton): Skeleton {
  if (Array.isArray(a)) {
    if (!Array.isArray(b) || !b.length) return a;
    return a.length ? [mergeShape(a[0], b[0])] : b;
  }
  if (a !== null && typeof a === 'object') {
    if (b === null || typeof b !== 'object' || Array.isArray(b)) return a;
    const out: Record<string, Skeleton> = { ...a };
    for (const [k, v] of Object.entries(b)) out[k] = k in out ? mergeShape(out[k], v) : v;
    return out;
  }
  return a === 'null' ? b : a;
}

/**
 * Lists every difference between the daemon's skeleton and the mock's.
 * `null` on either side matches any type (the daemon sends null for an
 * absent timestamp), and an empty array on either side matches any element.
 * `optional` names fields the daemon omits when empty (Go omitempty), as
 * paths written like map_paths (`[].run_gone`, `points[].x`); the mock may
 * leave them out.
 */
export function diffSkeleton(daemon: Skeleton, mock: Skeleton, path = '$', optional: string[] = []): string[] {
  if (daemon === 'null' || mock === 'null') return [];
  if (Array.isArray(daemon) || Array.isArray(mock)) {
    if (!Array.isArray(daemon) || !Array.isArray(mock)) return [`${path}: daemon ${kind(daemon)}, mock ${kind(mock)}`];
    if (!daemon.length || !mock.length) return [];
    return diffSkeleton(daemon[0], mock[0], `${path}[]`, optional);
  }
  if (typeof daemon === 'object' || typeof mock === 'object') {
    if (typeof daemon !== 'object' || typeof mock !== 'object') return [`${path}: daemon ${kind(daemon)}, mock ${kind(mock)}`];
    const out: string[] = [];
    for (const key of Object.keys(daemon)) {
      if (!(key in mock)) {
        if (!optional.includes(`${path}.${key}`.replace(/^\$\.?/, ''))) out.push(`${path}.${key}: missing from mock`);
      } else out.push(...diffSkeleton(daemon[key], mock[key], `${path}.${key}`, optional));
    }
    for (const key of Object.keys(mock)) {
      if (!(key in daemon)) out.push(`${path}.${key}: not sent by the daemon`);
    }
    return out;
  }
  return daemon === mock ? [] : [`${path}: daemon ${daemon}, mock ${mock}`];
}

function kind(s: Skeleton): string {
  if (Array.isArray(s)) return 'array';
  return typeof s === 'object' ? 'object' : s;
}

function valueKind(v: unknown): string {
  if (Array.isArray(v)) return 'array';
  if (v === null || v === undefined) return 'null';
  return typeof v === 'object' ? 'object' : typeof v;
}

/**
 * Like diffSkeleton, but walks the mock's value itself, so every element of
 * an array is checked against the daemon's element shape, not just the first
 * (#963). `maps` and `optional` are written like map_paths and
 * optional_paths.
 */
export function diffValue(
  daemon: Skeleton, value: unknown, maps: Record<string, boolean> = {}, optional: string[] = [], path = '',
): string[] {
  const at = path ? `$${path.startsWith('[') ? '' : '.'}${path}` : '$';
  if (daemon === 'null' || value === null || value === undefined) return [];
  if (Array.isArray(daemon) || Array.isArray(value)) {
    if (!Array.isArray(daemon) || !Array.isArray(value)) return [`${at}: daemon ${kind(daemon)}, mock ${valueKind(value)}`];
    if (!daemon.length) return [];
    return [...new Set(value.flatMap((v) => diffValue(daemon[0], v, maps, optional, `${path}[]`)))];
  }
  if (typeof daemon === 'object' || (typeof value === 'object' && value !== null)) {
    if (typeof daemon !== 'object' || typeof value !== 'object') return [`${at}: daemon ${kind(daemon)}, mock ${valueKind(value)}`];
    const obj = value as Record<string, unknown>;
    const child = (k: string) => (path ? `${path}.${k}` : k);
    if (maps[path]) {
      if (!('*' in daemon)) return [];
      return [...new Set(Object.values(obj).flatMap((v) => diffValue(daemon['*'], v, maps, optional, child('*'))))];
    }
    const out: string[] = [];
    for (const key of Object.keys(daemon)) {
      if (!(key in obj)) {
        if (!optional.includes(child(key))) out.push(`${at}.${key}: missing from mock`);
      } else out.push(...diffValue(daemon[key], obj[key], maps, optional, child(key)));
    }
    for (const key of Object.keys(obj)) {
      if (key in daemon) continue;
      // An omitempty field the generator never saw populated has no shape to
      // check against; say how to record one rather than call it unknown.
      out.push(optional.includes(child(key))
        ? `${at}.${key}: optional, but its shape is not recorded; seed it in internal/api/contract_endpoints_test.go`
        : `${at}.${key}: not sent by the daemon`);
    }
    return out;
  }
  const t = valueKind(value);
  return daemon === t ? [] : [`${at}: daemon ${daemon}, mock ${t}`];
}
