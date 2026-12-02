<?php
// control.php – AJAX endpoint for Vault service start/stop/status.
// Called by Vault.page JavaScript to manage the daemon without full page reload.

require_once __DIR__ . '/api.php';

header('Content-Type: application/json');

$RC = $RC ?? '/etc/rc.d/rc.vault';
$PIDFILE = $PIDFILE ?? ($GLOBALS['VAULT_PIDFILE'] ?? '/var/run/vault.pid');
$PROC_ROOT = $PROC_ROOT ?? ($GLOBALS['VAULT_PROC_ROOT'] ?? '/proc');
$CONFIG = $CONFIG ?? '/boot/config/plugins/vault/vault.cfg';

$action = $_POST['action'] ?? $_GET['action'] ?? 'status';

// State-changing actions must be POST requests.
if ($action !== 'status' && ($_SERVER['REQUEST_METHOD'] ?? '') !== 'POST') {
    http_response_code(405);
    echo json_encode(['error' => 'State-changing actions require POST']);
    exit;
}

// Note: Unraid's web framework (emhttp/nginx) validates the csrf_token POST
// field at the gateway level for plugin pages and rejects requests with an
// invalid token before forwarding them to PHP. On success it also strips the
// csrf_token field from $_POST. Re-validating here would always fail (the
// stripped field is no longer visible) and produce a spurious 403 (issue
// observed when clicking Stop/Restart from Settings → Vault). The page-level
// auth and the gateway CSRF check together protect this endpoint.

// build_response shapes the JSON envelope returned for service-control actions
// so the frontend can distinguish running, starting, and stopped states as well
// as a successful state change from a silent failure (issues #71, #735).
function build_response(int $rc, array $out) {
    global $PIDFILE, $PROC_ROOT;
    $status = vault_service_status($PIDFILE, $PROC_ROOT);
    $output = trim(implode("\n", $out));
    $resp = [
        'state' => $status['state'],
        'running' => $status['running'],
        'success' => ($rc === 0),
        'exit_code' => (int) $rc,
    ];
    if (isset($status['version'])) {
        $resp['version'] = $status['version'];
    }
    if ($rc !== 0) {
        $resp['error'] = $output !== '' ? $output : 'rc.vault exited with status ' . (int) $rc;
    }
    if ($output !== '') {
        $resp['output'] = $output;
    }
    return $resp;
}

switch ($action) {
    case 'start':
        $out = [];
        exec(escapeshellarg($RC) . ' start 2>&1', $out, $rc);
        usleep(500000);
        echo json_encode(build_response($rc, $out));
        break;

    case 'stop':
        $out = [];
        exec(escapeshellarg($RC) . ' stop 2>&1', $out, $rc);
        usleep(500000);
        echo json_encode(build_response($rc, $out));
        break;

    case 'restart':
        $out = [];
        exec(escapeshellarg($RC) . ' restart 2>&1', $out, $rc);
        usleep(500000);
        echo json_encode(build_response($rc, $out));
        break;

    case 'navlink':
        // Toggle the optional "Backups" top-navigation quick link (#162).
        // Writes NAV_LINK into vault.cfg; Backups.page's Cond header reads it
        // via parse_plugin_cfg on nav render. No daemon restart needed.
        $enabled = $_POST['enabled'] ?? '';
        if (!in_array($enabled, ['yes', 'no'], true)) {
            http_response_code(400);
            echo json_encode(['error' => "enabled must be 'yes' or 'no'"]);
            break;
        }
        // Line-based upsert so every other key in vault.cfg is preserved.
        $lines = [];
        if (file_exists($CONFIG)) {
            $raw = @file_get_contents($CONFIG);
            if ($raw !== false && $raw !== '') {
                $split = preg_split('/\r?\n/', rtrim($raw, "\r\n"));
                if (is_array($split)) {
                    $lines = $split;
                }
            }
        }
        $lines = array_values(array_filter($lines, function ($l) {
            return !preg_match('/^\\s*NAV_LINK\\s*=/', $l);
        }));
        $lines[] = "NAV_LINK='{$enabled}'";
        $written = file_put_contents($CONFIG, implode("\n", $lines) . "\n", LOCK_EX);
        if ($written === false) {
            http_response_code(500);
            echo json_encode(['error' => 'Failed to write config file']);
            break;
        }
        echo json_encode(['success' => true, 'nav_link' => $enabled]);
        break;

    case 'reset-config':
        // Reset vault.cfg to defaults, preserving SERVICE, SNAPSHOT_PATH, and USB_BACKUP_ENABLED.
        $service = 'yes';
        $snapshot = '';
        $usbBackup = 'true';
        if (file_exists($CONFIG)) {
            $ini = @parse_ini_file($CONFIG, false, INI_SCANNER_RAW);
            if (is_array($ini)) {
                $trimQuotes = " \t\n\r\0\x0B\"'";
                $service = trim((string) ($ini['SERVICE'] ?? 'yes'), $trimQuotes);
                $snapshot = trim((string) ($ini['SNAPSHOT_PATH'] ?? ''), $trimQuotes);
                $usbBackup = strtolower(trim((string) ($ini['USB_BACKUP_ENABLED'] ?? 'true'), $trimQuotes));
            }
        }
        // Constrain SERVICE to an allowlist.
        if (!in_array($service, ['yes', 'no'], true)) {
            $service = 'yes';
        }
        // Constrain USB_BACKUP_ENABLED to a strict true/false allowlist.
        if (!in_array($usbBackup, ['true', 'false'], true)) {
            $usbBackup = 'true';
        }
        // Sanitize SNAPSHOT_PATH: only allow absolute paths with safe characters.
        // Reject leading dots to prevent hidden directory creation.
        $snapshot = preg_replace('/[^a-zA-Z0-9_\-\/. ]/', '', $snapshot);
        $snapshot = ltrim($snapshot, '.');
        // Write values in single quotes to prevent shell expansion when sourced.
        $content = "SERVICE='{$service}'\nPORT='24085'\nBIND_ADDRESS='127.0.0.1'\nSNAPSHOT_PATH='{$snapshot}'\nUSB_BACKUP_ENABLED='{$usbBackup}'\n";
        $written = file_put_contents($CONFIG, $content, LOCK_EX);
        if ($written === false) {
            http_response_code(500);
            echo json_encode(['error' => 'Failed to write config file']);
            break;
        }
        // Restart daemon if live (running or starting) so it picks up the defaults.
        $pre_status = vault_service_status($PIDFILE, $PROC_ROOT);
        $was_live = ($pre_status['state'] !== 'stopped');
        $restart_ok = true;
        if ($was_live) {
            $out = [];
            exec(escapeshellarg($RC) . ' restart 2>&1', $out, $rc);
            usleep(500000);
            $restart_ok = ($rc === 0);
        }
        $post_status = vault_service_status($PIDFILE, $PROC_ROOT);
        $response = [
            'state' => $post_status['state'],
            'running' => $post_status['running'],
            'reset' => true,
        ];
        if (isset($post_status['version'])) {
            $response['version'] = $post_status['version'];
        }
        if ($was_live && !$restart_ok) {
            $response['warning'] = 'Daemon restart may have failed';
        }
        echo json_encode($response);
        break;

    case 'status':
        echo json_encode(vault_service_status($PIDFILE, $PROC_ROOT));
        break;

    default:
        http_response_code(400);
        echo json_encode(['error' => 'Invalid action']);
}
