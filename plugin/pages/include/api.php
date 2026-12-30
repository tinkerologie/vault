<?php
// --- Config helpers ---

$VAULT_CFG = $VAULT_CFG ?? '/boot/config/plugins/vault/vault.cfg';
$VAULT_PIDFILE = $VAULT_PIDFILE ?? '/var/run/vault.pid';
$VAULT_PROC_ROOT = $VAULT_PROC_ROOT ?? '/proc';

$VAULT_DEFAULTS = [
    'PORT' => '24085',
    'BIND_ADDRESS' => '127.0.0.1',
    'MDNS_ADVERTISE' => 'yes',
];

function vault_load_config() {
    global $VAULT_CFG, $VAULT_DEFAULTS;
    $cfg = $VAULT_DEFAULTS;
    if (file_exists($VAULT_CFG)) {
        $ini = @parse_ini_file($VAULT_CFG, false, INI_SCANNER_RAW);
        if (is_array($ini)) {
            $cfg = array_merge($cfg, $ini);
        }
    }
    return $cfg;
}

// Light or dark to match Unraid's theme, or null for anything we can't map, such
// as a custom theme or an unreadable file: the SPA then keeps its own default.
function vault_detect_host_theme($cfg = '/boot/config/plugins/dynamix/dynamix.cfg') {
    if (!is_file($cfg)) {
        return null;
    }
    $ini = @parse_ini_file($cfg, true);
    if (!is_array($ini) || !isset($ini['display']['theme'])) {
        return null;
    }
    $themes = ['black' => 'dark', 'gray' => 'dark', 'white' => 'light', 'azure' => 'light'];
    return $themes[(string) $ini['display']['theme']] ?? null;
}

// Presentation hints for app.php, which serves both the Backups frame and the
// new-tab launcher. Only the frame asks for embed=1 (#526).
function vault_embed_runtime_config($query, $cfg = '/boot/config/plugins/dynamix/dynamix.cfg') {
    $embedded = ($query['embed'] ?? '') === '1';
    return [
        'presentation' => $embedded ? 'embedded' : 'standalone',
        'hostTheme' => $embedded ? vault_detect_host_theme($cfg) : null,
    ];
}

// The port and bind address choose where the proxy sends requests, so a value
// that apply.sh would refuse falls back to the default here too.
function vault_get_port() {
    global $VAULT_DEFAULTS;
    $cfg = vault_load_config();
    $port = trim((string) ($cfg['PORT'] ?? ''), " \t\n\r\0\x0B\"'");
    if (preg_match('/^[0-9]{1,5}$/', $port) !== 1 || (int) $port < 1024 || (int) $port > 65535) {
        return $VAULT_DEFAULTS['PORT'];
    }
    return $port;
}

function vault_get_bind_address() {
    $cfg = vault_load_config();
    $bind = trim((string) ($cfg['BIND_ADDRESS'] ?? ''), " \t\n\r\0\x0B\"'");
    if ($bind === '' || !vault_is_allowed_bind_address($bind)) {
        return '127.0.0.1';
    }
    return $bind;
}

// A bind address must be loopback, a wildcard, or assigned to this host, so the
// proxy can only ever reach the local daemon, including on a LAN-IP bind.
function vault_is_allowed_bind_address($bind, $localAddresses = null) {
    if (vault_is_loopback_bind_address($bind) || vault_is_wildcard_bind_address($bind)) {
        return true;
    }
    $packed = @inet_pton(trim($bind, '[]'));
    if ($packed === false) {
        return false;
    }
    foreach ($localAddresses ?? vault_interface_addresses() as $address) {
        if (@inet_pton($address) === $packed) {
            return true;
        }
    }
    return false;
}

// Every address on this host, including interfaces the bind picker hides, as
// apply.sh accepts those too. Empty if they cannot be read, which fails closed.
function vault_interface_addresses() {
    static $addresses = null;
    if ($addresses !== null) {
        return $addresses;
    }
    $addresses = [];
    $interfaces = function_exists('net_get_interfaces') ? @net_get_interfaces() : false;
    if (is_array($interfaces)) {
        foreach ($interfaces as $interface) {
            foreach ($interface['unicast'] ?? [] as $unicast) {
                if (isset($unicast['address'])) {
                    $addresses[] = $unicast['address'];
                }
            }
        }
    }
    if ($addresses === []) {
        $addresses = array_column(vault_get_local_ips(), 'ip');
    }
    return $addresses;
}

function vault_ip_binary() {
    // php-fpm's PATH may not include /usr/sbin, where Unraid keeps `ip`.
    foreach (['/usr/sbin/ip', '/sbin/ip'] as $candidate) {
        if (is_executable($candidate)) {
            return $candidate;
        }
    }
    return 'ip';
}

function vault_get_local_ips() {
    $ip = vault_ip_binary();
    // Keys must be non-numeric: PHP casts '4'/'6' array keys to int, which
    // made the strict $family === '4' comparison below never match (#136).
    $commands = [
        'v4' => $ip . ' -4 addr show 2>/dev/null',
        'v6' => $ip . ' -6 addr show 2>/dev/null',
    ];

    $result = [];
    $seen = [];

    foreach ($commands as $family => $command) {
        $output = @shell_exec($command);
        if (!$output) {
            continue;
        }

        $lines = explode("\n", trim($output));
        $iface = '';
        foreach ($lines as $line) {
            if (preg_match('/^\d+:\s+(\S+):/', $line, $m)) {
                $iface = $m[1];
            }

            // Skip Docker bridges, libvirt bridges, and veth pairs.
            if ($iface !== '' && preg_match('/^(docker|br-[0-9a-f]{12}|virbr|veth)/', $iface)) {
                continue;
            }

            if ($family === 'v4') {
                if (!preg_match('/inet\s+([0-9.]+)\//', $line, $m) || $m[1] === '127.0.0.1') {
                    continue;
                }
            } else {
                if (!preg_match('/inet6\s+([0-9a-fA-F:]+)\//', $line, $m) || strtolower($m[1]) === '::1') {
                    continue;
                }
                // Skip link-local addresses (fe80::).
                if (stripos($m[1], 'fe80:') === 0) {
                    continue;
                }
                // Validate the extracted address is a well-formed IPv6 address.
                if (!filter_var($m[1], FILTER_VALIDATE_IP, FILTER_FLAG_IPV6)) {
                    continue;
                }
            }

            $ip = $m[1];
            $key = $family . ':' . strtolower($ip);
            if (isset($seen[$key])) {
                continue;
            }

            $seen[$key] = true;
            $result[] = ['ip' => $ip, 'iface' => $iface, 'family' => $family];
        }
    }
    return $result;
}

function vault_is_loopback_bind_address($bind = null) {
    $bind = trim((string) ($bind ?? vault_get_bind_address()));
    $normalized = strtolower(trim($bind, '[]'));
    return in_array($normalized, ['127.0.0.1', '::1', 'localhost'], true);
}

function vault_is_wildcard_bind_address($bind = null) {
    $bind = trim((string) ($bind ?? vault_get_bind_address()));
    $normalized = strtolower(trim($bind, '[]'));
    return $normalized === '0.0.0.0' || $normalized === '::';
}

function vault_detect_time_format() {
    $cfg = '/boot/config/plugins/dynamix/dynamix.cfg';
    if (!file_exists($cfg)) {
        return 'auto';
    }
    $ini = @parse_ini_file($cfg, true);
    if (!is_array($ini)) {
        return 'auto';
    }
    // Check [display][time] first, then fall back to [notify][time].
    // Unraid 7.x stores the user-facing time format in [notify][time]
    // while [display][date] uses strftime-style "%c" (locale-dependent).
    $fmt = '';
    if (isset($ini['display']['time'])) {
        $fmt = (string) $ini['display']['time'];
    } elseif (isset($ini['notify']['time'])) {
        $fmt = (string) $ini['notify']['time'];
    }
    if ($fmt === '') {
        return 'auto';
    }
    // PHP date() uppercase H or G indicate 24-hour format
    if (preg_match('/[HG]/', $fmt)) {
        return '24h';
    }
    return '12h';
}

function vault_http_host($host) {
    $host = trim((string) $host);
    if ($host === '') {
        return '127.0.0.1';
    }
    if (strpos($host, ':') !== false && $host[0] !== '[') {
        return '[' . $host . ']';
    }
    return $host;
}

function vault_target_url($path = '') {
    $port = vault_get_port();
    $bind = vault_get_bind_address();
    // For wildcard addresses, connect via IPv4 loopback (works for both 0.0.0.0 and ::).
    // For specific or loopback addresses, use the configured address directly so that
    // ::1 connects via [::1] instead of 127.0.0.1 (which would fail if the daemon
    // only listens on IPv6).
    if (vault_is_wildcard_bind_address($bind)) {
        $host = '127.0.0.1';
    } else {
        $host = vault_http_host($bind);
    }
    return 'http://' . $host . ':' . $port . $path;
}

function vault_proxy_header() {
    return 'X-Vault-Proxy: unraid-plugin-proxy';
}

// cURL budgets for daemon requests. A few requests legitimately take far
// longer than a normal call: restore-point contents enumerates a whole
// archive index on remote storage (issue #449), and the dedup key rewrap
// after a recovery derives a key per destination (issue #451). Layer order:
// daemon 120 s (handlers.RestorePointContentsWriteTimeout,
// handlers.DedupRewrapWriteTimeout) < proxy 125 s < browser 130 s
// (LONG_REQUEST_TIMEOUT_MS in web/src/lib/api.js).
const VAULT_HTTP_TIMEOUT_DEFAULT = 10;
const VAULT_HTTP_TIMEOUT_CONTENTS = 125;
const VAULT_HTTP_TIMEOUT_MIGRATION = 605;
const VAULT_HTTP_CONNECT_TIMEOUT = 5;
// Flash Drive downloads restore the whole boot drive into staging before the
// first byte, then stream it: daemon 30 min
// (handlers.FlashExportWriteTimeout) < proxy 1830 s < browser.
const VAULT_HTTP_TIMEOUT_DOWNLOAD = 1830;
// cURL error code for an expired CURLOPT_TIMEOUT.
const VAULT_CURLE_OPERATION_TIMEDOUT = 28;

// Reports whether a request is one of the long-running routes above: GET
// restore-point contents, POST dedup key rewrap, POST restore-request approval/review,
// POST storage health-check, scan or import, or POST alert tests (Notification Channel and Dead
// Man's Switch, which may wait on a slow endpoint and retry). The query string is
// ignored and the path must match exactly.
function vault_is_long_request($method, $path) {
    $route = parse_url((string) $path, PHP_URL_PATH);
    if (!is_string($route)) {
        return false;
    }
    $method = strtoupper((string) $method);
    return ($method === 'GET' && preg_match('#^/api/v1/jobs/[^/]+/restore-points/[^/]+/contents$#', $route) === 1)
        || ($method === 'POST' && $route === '/api/v1/storage/dedup-keys/rewrap')
        || ($method === 'POST' && preg_match('#^/api/v1/restore-requests/[a-f0-9]{32}/(approve|review)$#', $route) === 1)
        || ($method === 'POST' && preg_match('#^/api/v1/storage/[1-9][0-9]*/(health-check|scan|import)$#', $route) === 1)
        || ($method === 'POST' && preg_match('#^/api/v1/notifications/channels/([1-9][0-9]*/)?test$#', $route) === 1)
        || ($method === 'POST' && preg_match('#^/api/v1/(jobs/[1-9][0-9]*/)?dead-mans-switch/test$#', $route) === 1);
}

// Reports whether a request is a long-running guided migration operation whose
// daemon write deadline is extended to 10 minutes.
function vault_is_long_migration_request($method, $path) {
    $route = parse_url((string) $path, PHP_URL_PATH);
    if (!is_string($route)) {
        return false;
    }
    $method = strtoupper((string) $method);
    return ($method === 'POST' && $route === '/api/v1/migrations/appdata/sessions/discover')
        || ($method === 'POST' && $route === '/api/v1/migrations/appdata/repair/scan')
        || ($method === 'POST' && $route === '/api/v1/migrations/appdata/repair/apply')
        || ($method === 'POST' && preg_match('#^/api/v1/migrations/appdata/sessions/[1-9][0-9]*/(refresh|verify|import)$#', $route) === 1)
        || ($method === 'POST' && preg_match('#^/api/v1/migrations/appdata/sessions/[1-9][0-9]*/schedules/[^/]+/validate$#', $route) === 1)
        || ($method === 'GET' && preg_match('#^/api/v1/migrations/appdata/sessions/[1-9][0-9]*/artifacts/[1-9][0-9]*/contents$#', $route) === 1)
        || ($method === 'POST' && preg_match('#^/api/v1/migrations/appdata/sessions/[1-9][0-9]*/artifacts/[1-9][0-9]*/(restore|inplace-plan|inplace-restore)$#', $route) === 1);
}

// Reports whether a request is a Flash Drive download, which the proxy streams
// to the browser instead of buffering (a boot drive ZIP can exceed 1 GB).
function vault_is_stream_download($method, $path) {
    $route = parse_url((string) $path, PHP_URL_PATH);
    if (!is_string($route)) {
        return false;
    }
    return strtoupper((string) $method) === 'POST'
        && preg_match('#^/api/v1/restore-points/[1-9][0-9]*/flash-(zip|file)$#', $route) === 1;
}

// Streams one daemon response straight to the client: the status and the
// download headers are sent with the first byte, then the body is relayed in
// chunks without holding it in memory. Returns false, having sent nothing,
// when the daemon could not be reached or answered no body at all.
function vault_stream_request($method, $path, $payload = null, $extraHeaders = []) {
    $ch = curl_init(vault_target_url($path));
    $headers = array_merge([vault_proxy_header()], $extraHeaders);
    $responseHeaders = [];
    $started = false;
    $start = static function($ch) use (&$responseHeaders, &$started) {
        if ($started) {
            return;
        }
        $started = true;
        $status = (int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE);
        http_response_code($status > 0 ? $status : 502);
        header('X-Content-Type-Options: nosniff');
        header('Content-Type: ' . ($responseHeaders['content-type'] ?? 'application/json'));
        foreach (['content-disposition', 'cache-control', 'content-length'] as $name) {
            if (!empty($responseHeaders[$name])) {
                header(ucwords($name, '-') . ': ' . $responseHeaders[$name]);
            }
        }
    };
    curl_setopt($ch, CURLOPT_CUSTOMREQUEST, strtoupper($method));
    curl_setopt($ch, CURLOPT_TIMEOUT, VAULT_HTTP_TIMEOUT_DOWNLOAD);
    curl_setopt($ch, CURLOPT_CONNECTTIMEOUT, VAULT_HTTP_CONNECT_TIMEOUT);
    curl_setopt($ch, CURLOPT_FOLLOWLOCATION, false);
    curl_setopt($ch, CURLOPT_PROXY, '');
    curl_setopt($ch, CURLOPT_HEADERFUNCTION, static function($curl, $headerLine) use (&$responseHeaders) {
        $parts = explode(':', $headerLine, 2);
        if (count($parts) === 2) {
            $responseHeaders[strtolower(trim($parts[0]))] = trim($parts[1]);
        }
        return strlen($headerLine);
    });
    curl_setopt($ch, CURLOPT_WRITEFUNCTION, static function($curl, $chunk) use ($start) {
        $start($curl);
        echo $chunk;
        flush();
        return strlen($chunk);
    });
    if ($payload !== null && $payload !== '') {
        curl_setopt($ch, CURLOPT_POSTFIELDS, $payload);
        $headers[] = 'Content-Type: application/json';
    }
    curl_setopt($ch, CURLOPT_HTTPHEADER, $headers);
    while (ob_get_level() > 0) {
        ob_end_flush();
    }
    $ok = curl_exec($ch) !== false;
    if ($ok) {
        $start($ch);
    }
    unset($ch);
    return $started;
}

// Returns the cURL CURLOPT_TIMEOUT (seconds) for a daemon request.
function vault_request_timeout($method, $path) {
    if (vault_is_long_migration_request($method, $path)) {
        return VAULT_HTTP_TIMEOUT_MIGRATION;
    }
    return vault_is_long_request($method, $path)
        ? VAULT_HTTP_TIMEOUT_CONTENTS
        : VAULT_HTTP_TIMEOUT_DEFAULT;
}

// Sends one request to the local daemon. Returns ok/status/body/content_type/
// headers plus cURL error and errno, so callers can tell a timeout (errno 28)
// from an unreachable daemon.
function vault_http_request($method, $path, $payload = null, $extraHeaders = []) {
    $ch = curl_init(vault_target_url($path));
    $headers = array_merge([vault_proxy_header()], $extraHeaders);
    $responseHeaders = [];

    curl_setopt($ch, CURLOPT_RETURNTRANSFER, true);
    curl_setopt($ch, CURLOPT_CUSTOMREQUEST, strtoupper($method));
    curl_setopt($ch, CURLOPT_TIMEOUT, vault_request_timeout($method, $path));
    curl_setopt($ch, CURLOPT_CONNECTTIMEOUT, VAULT_HTTP_CONNECT_TIMEOUT);
    curl_setopt($ch, CURLOPT_FOLLOWLOCATION, false);
    // Native prepend can set proxy environment variables. This request is
    // always to Vault on this host, including when it contains an approval.
    curl_setopt($ch, CURLOPT_PROXY, '');
    curl_setopt($ch, CURLOPT_HEADERFUNCTION, static function($curl, $headerLine) use (&$responseHeaders) {
        $length = strlen($headerLine);
        $parts = explode(':', $headerLine, 2);
        if (count($parts) === 2) {
            $responseHeaders[strtolower(trim($parts[0]))] = trim($parts[1]);
        }
        return $length;
    });

    if ($payload !== null && $payload !== '') {
        curl_setopt($ch, CURLOPT_POSTFIELDS, $payload);
        $headers[] = 'Content-Type: application/json';
    }

    if (!empty($headers)) {
        curl_setopt($ch, CURLOPT_HTTPHEADER, $headers);
    }

    $body = curl_exec($ch);
    $error = curl_error($ch);
    $errno = curl_errno($ch);
    $status = (int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE);
    $contentType = curl_getinfo($ch, CURLINFO_CONTENT_TYPE) ?: 'application/json';
    unset($ch);

    return [
        'ok' => $error === '',
        'status' => $status,
        'body' => $body === false ? '' : $body,
        'content_type' => $contentType,
        'headers' => $responseHeaders,
        'error' => $error,
        'errno' => $errno,
    ];
}

// --- API helpers ---

function vault_api($method, $endpoint, $data = null) {
    $payload = $data === null ? null : json_encode($data);
    $result = vault_http_request($method, "/api/v1" . $endpoint, $payload, ['Accept: application/json']);
    if (!$result['ok']) {
        return null;
    }
    return json_decode($result['body'], true);
}

function vault_get($endpoint) { return vault_api('GET', $endpoint); }
function vault_post($endpoint, $data = null) { return vault_api('POST', $endpoint, $data); }
function vault_put($endpoint, $data) { return vault_api('PUT', $endpoint, $data); }
function vault_delete($endpoint) { return vault_api('DELETE', $endpoint); }

// --- Service readiness helpers ---

function vault_is_live_daemon_pid($pidFile = null, $procRoot = null) {
    $pidFile = $pidFile ?? ($GLOBALS['VAULT_PIDFILE'] ?? '/var/run/vault.pid');
    $procRoot = $procRoot ?? ($GLOBALS['VAULT_PROC_ROOT'] ?? '/proc');

    if (!is_string($pidFile) || $pidFile === '' || !is_file($pidFile) || !is_readable($pidFile)) {
        return false;
    }
    $raw = @file_get_contents($pidFile);
    if ($raw === false) {
        return false;
    }
    $pidStr = trim($raw);
    if (preg_match('/^[1-9][0-9]*$/', $pidStr) !== 1) {
        return false;
    }

    $statPath = rtrim((string) $procRoot, '/') . '/' . $pidStr . '/stat';
    if (!is_file($statPath) || !is_readable($statPath)) {
        return false;
    }
    $stat = @file_get_contents($statPath);
    if ($stat === false || $stat === '') {
        return false;
    }

    // Parse "<pid> (<comm>) <state> ..." using outer parentheses because comm may contain spaces or ')'.
    $open = strpos($stat, '(');
    $close = strrpos($stat, ')');
    if ($open === false || $close === false || $close <= $open) {
        return false;
    }

    $comm = substr($stat, $open + 1, $close - $open - 1);
    if ($comm !== 'vault') {
        return false;
    }

    $rest = ltrim(substr($stat, $close + 1));
    if ($rest === '') {
        return false;
    }
    return !in_array($rest[0], ['Z', 'X', 'x'], true);
}

function vault_service_status($pidFile = null, $procRoot = null) {
    $res = vault_http_request('GET', '/api/v1/health', null, ['Accept: application/json']);
    if ($res['ok'] && $res['status'] >= 200 && $res['status'] < 300) {
        $health = json_decode($res['body'], true);
        if (is_array($health) && (($health['status'] ?? '') === 'ok')) {
            $status = [
                'state' => 'running',
                'running' => true,
            ];
            if (isset($health['version']) && is_string($health['version']) && $health['version'] !== '') {
                $status['version'] = $health['version'];
            }
            return $status;
        }
    }

    if (vault_is_live_daemon_pid($pidFile, $procRoot)) {
        return [
            'state' => 'starting',
            'running' => false,
        ];
    }

    return [
        'state' => 'stopped',
        'running' => false,
    ];
}
?>
