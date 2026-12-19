// Shape contract helpers (#890). Mirrors shapeSkeleton in
// internal/api/handlers/contract_shapes_test.go: scalars become their JSON type
// name, arrays keep their first element, and data-keyed maps collapse to "*".

export type Skeleton = string | Skeleton[] | { [key: string]: Skeleton };

export function shapeSkeleton(value: unknown, path = '', maps: Record<string, boolean> = {}): Skeleton {
  if (value === null || value === undefined) return 'null';
  if (Array.isArray(value)) {
    return value.length ? [shapeSkeleton(value[0], `${path}[]`, maps)] : [];
  }
  if (typeof value === 'object') {
    const obj = value as Record<string, unknown>;
    if (maps[path]) {
      const keys = Object.keys(obj).sort();
      return keys.length ? { '*': shapeSkeleton(obj[keys[0]], `${path}.*`, maps) } : {};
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
