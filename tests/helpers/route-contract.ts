// Route contract helpers (#963). tests/contracts/daemon-routes.json lists the
// daemon's routes, walked from the Chi router by TestDaemonRouteContract; these
// helpers find the API calls the Web UI makes and match paths to routes.
import { readdirSync, readFileSync } from 'node:fs';
import { join, relative } from 'node:path';

/** One API call found in the Web UI source. */
export interface FrontendCall {
  method: string;
  /** /api/v1 path with each interpolated segment written as {} and no query; '' when the path is not a literal. */
  path: string;
  /** The path argument's source, when it is not a literal. */
  expr?: string;
  /** file:line of the call. */
  where: string;
}

const METHODS = 'GET|POST|PUT|PATCH|DELETE';
// request('GET', path), buildApiRequest('GET', path): the method is the first argument.
const WITH_METHOD = new RegExp(`\\b(?:request|buildApiRequest)\\(\\s*(['"])(${METHODS})\\1\\s*,\\s*`, 'g');
// downloadPost(path) always POSTs; discovery(path) always GETs.
const IMPLIED_METHOD: Record<string, string> = { downloadPost: 'POST', discovery: 'GET' };
const IMPLIED = /\b(downloadPost|discovery)\(/g;
// The WebSocket is opened by URL, not through buildApiRequest.
const WEBSOCKET = /`[^`]*\/api\/v1(\/ws)`/g;

/** Index just past the string or template literal starting at i. */
function skipLiteral(src: string, i: number): number {
  const quote = src[i];
  let j = i + 1;
  while (j < src.length && src[j] !== quote) {
    if (src[j] === '\\') j += 2;
    else if (quote === '`' && src.startsWith('${', j)) j = skipBalanced(src, j + 1);
    else j++;
  }
  return j + 1;
}

/** Index just past the bracket group opening at i, skipping literals inside it. */
function skipBalanced(src: string, i: number): number {
  const close: Record<string, string> = { '(': ')', '[': ']', '{': '}' };
  const stack = [close[src[i]]];
  let j = i + 1;
  while (j < src.length && stack.length) {
    const c = src[j];
    if (c === '\'' || c === '"' || c === '`') { j = skipLiteral(src, j); continue; }
    if (close[c]) stack.push(close[c]);
    else if (c === stack[stack.length - 1]) stack.pop();
    j++;
  }
  return j;
}

/** The argument expression starting at i, up to its top-level ',' or ')'. */
function argument(src: string, i: number): string {
  let j = i;
  while (j < src.length && src[j] !== ',' && src[j] !== ')') {
    const c = src[j];
    if (c === '\'' || c === '"' || c === '`') j = skipLiteral(src, j);
    else if (c === '(' || c === '[' || c === '{') j = skipBalanced(src, j);
    else j++;
  }
  return src.slice(i, j);
}

/**
 * A template literal's text with each interpolation written as {}. An
 * interpolation that only appends a query string (`${qs ? '?' + qs : ''}`)
 * is dropped.
 */
function templateText(tpl: string): string {
  let out = '';
  for (let j = 1; j < tpl.length - 1;) {
    if (tpl[j] === '\\') { out += tpl.slice(j, j + 2); j += 2; continue; }
    if (tpl.startsWith('${', j)) {
      const end = skipBalanced(tpl, j + 1);
      const expr = tpl.slice(j + 2, end - 1);
      if (!/['"`][?&]/.test(expr)) out += '{}';
      j = end;
      continue;
    }
    out += tpl[j++];
  }
  return out;
}

/** The API paths an argument expression can evaluate to: its literals that start with '/'. */
function literalPaths(expr: string): string[] {
  const paths: string[] = [];
  for (let j = 0; j < expr.length;) {
    const c = expr[j];
    if (c === '\'' || c === '"' || c === '`') {
      const end = skipLiteral(expr, j);
      const lit = expr.slice(j, end);
      const text = c === '`' ? templateText(lit) : lit.slice(1, -1);
      if (text.startsWith('/')) paths.push(text.split('?')[0]);
      j = end;
    } else j++;
  }
  return paths;
}

function lineOf(src: string, index: number): number {
  return src.slice(0, index).split('\n').length;
}

/** Every Web UI source file (tests excluded) under dir. */
function sourceFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) => {
    const full = join(dir, e.name);
    if (e.isDirectory()) return e.name === 'test-support' ? [] : sourceFiles(full);
    return /\.(js|svelte)$/.test(e.name) && !/\.test\.js$/.test(e.name) ? [full] : [];
  });
}

/** Finds the API calls in one source file's text, in source order. */
export function scanSource(src: string, file: string): FrontendCall[] {
  const found: (FrontendCall & { index: number })[] = [];
  const add = (method: string, expr: string, index: number) => {
    const where = `${file}:${lineOf(src, index)}`;
    const paths = literalPaths(expr);
    if (!paths.length) found.push({ method, path: '', expr: expr.trim(), where, index });
    for (const p of paths) found.push({ method, path: `/api/v1${p}`, where, index });
  };
  for (const m of src.matchAll(WITH_METHOD)) add(m[2], argument(src, m.index + m[0].length), m.index);
  for (const m of src.matchAll(IMPLIED)) {
    if (/function\s+$/.test(src.slice(Math.max(0, m.index - 16), m.index))) continue; // the definition
    add(IMPLIED_METHOD[m[1]], argument(src, m.index + m[0].length), m.index);
  }
  for (const m of src.matchAll(WEBSOCKET)) {
    found.push({ method: 'GET', path: `/api/v1${m[1]}`, where: `${file}:${lineOf(src, m.index)}`, index: m.index });
  }
  return found.sort((a, b) => a.index - b.index).map(({ index: _index, ...call }) => call);
}

/** Finds every API call in the Web UI source under srcDir (web/src). */
export function scanFrontendCalls(srcDir: string): FrontendCall[] {
  const root = join(srcDir, '..', '..');
  return sourceFiles(srcDir).flatMap((file) => scanSource(readFileSync(file, 'utf8'), relative(root, file)));
}

/** "METHOD /path" for a call. */
export const callId = (c: { method: string; path: string }) => `${c.method} ${c.path}`;

function routeRegExp(pattern: string): RegExp {
  const body = pattern
    .replace(/\/$/, '')
    .split(/(\{[^}]+\}|\*)/)
    .map((part) => (part === '*' ? '.*' : part.startsWith('{') ? '[^/]+' : part.replace(/[.+?^$()|[\]\\]/g, '\\$&')))
    .join('');
  return new RegExp(`^${body}/?$`);
}

/**
 * The route ("METHOD /pattern") that serves method and path, or undefined.
 * {} placeholders in path stand for any one segment. As on Chi, a static
 * segment wins over a parameter.
 */
export function matchRoute(routes: readonly string[], method: string, path: string): string | undefined {
  const concrete = path.replace(/\{\}/g, '1');
  const hits = routes.filter((r) => {
    const [m, p] = r.split(' ');
    return m === method && routeRegExp(p).test(concrete);
  });
  // Prefer the most specific pattern: fewest parameters, then no wildcard.
  const params = (r: string) => (r.match(/\{|\*/g) ?? []).length;
  return hits.sort((a, b) => params(a) - params(b))[0];
}
