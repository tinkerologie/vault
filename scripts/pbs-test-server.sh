#!/usr/bin/env bash
# Turn a fresh Debian 13 amd64 container into a throwaway Proxmox Backup Server
# for the live tests of internal/pbs. Usage: docs/agents/pbs-testing.md.
#
# Run it as root inside the container. It is safe to run again, also to start
# the server after a restart of the container. It writes the settings for the
# tests, with their secrets, to /root/pbs-test.env and prints no secret.
set -euo pipefail

[ -f /.dockerenv ] || {
	echo "Run this inside a throwaway container only." >&2
	exit 1
}
[ "$(stat -f -c %T /run)" = tmpfs ] || {
	echo "Proxmox Backup Server needs a tmpfs on /run: add --tmpfs /run to docker run." >&2
	exit 1
}

store=vaulttest
bin=/usr/lib/x86_64-linux-gnu/proxmox-backup
manager=proxmox-backup-manager

if ! command -v $manager >/dev/null; then
	export DEBIAN_FRONTEND=noninteractive
	apt-get -qq update
	apt-get -qq install -y ca-certificates curl procps >/dev/null
	curl -fsSo /usr/share/keyrings/proxmox-archive-keyring.gpg \
		https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg
	cat >/etc/apt/sources.list.d/pbs.sources <<-'EOF'
		Types: deb
		URIs: http://download.proxmox.com/debian/pbs
		Suites: trixie
		Components: pbs-no-subscription
		Signed-By: /usr/share/keyrings/proxmox-archive-keyring.gpg
	EOF
	# There is no systemd here, so the packages must not start services.
	printf '#!/bin/sh\nexit 101\n' >/usr/sbin/policy-rc.d
	chmod +x /usr/sbin/policy-rc.d
	apt-get -qq update
	apt-get -qq install -y --no-install-recommends proxmox-backup-server proxmox-backup-client >/dev/null
fi

for dir in /run/proxmox-backup /etc/proxmox-backup /var/log/proxmox-backup /var/lib/proxmox-backup /store; do
	install -d -o backup -g backup "$dir"
done
chmod 700 /etc/proxmox-backup

# wait_for runs a command until it succeeds, for up to 30 seconds.
wait_for() {
	for _ in $(seq 60); do
		if "$@" >/dev/null 2>&1; then return 0; fi
		sleep 0.5
	done
	echo "Timed out: $*" >&2
	return 1
}

if ! pgrep -f "$bin/proxmox-backup-api" >/dev/null; then
	nohup $bin/proxmox-backup-api >/var/log/pbs-api.log 2>&1 &
	wait_for curl -s -o /dev/null http://127.0.0.1:82/
fi
if ! pgrep -f "$bin/proxmox-backup-proxy" >/dev/null; then
	nohup setpriv --reuid backup --regid backup --init-groups $bin/proxmox-backup-proxy >/var/log/pbs-proxy.log 2>&1 &
	wait_for curl -sk -o /dev/null https://127.0.0.1:8007/
fi

if [ ! -s /root/pbs-test.env ]; then
	$manager datastore create $store /store >/dev/null
	password=$(head -c 18 /dev/urandom | base64)
	$manager user create vault@pbs --password "$password"
	secret() { $manager user generate-token vault@pbs "$1" | grep -oE '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}' | head -1; }
	umask 077
	{
		echo "export VAULT_PBS_TEST_ADDR=127.0.0.1:8007"
		echo "export VAULT_PBS_TEST_DATASTORE=$store"
		echo "export VAULT_PBS_TEST_TOKEN='vault@pbs!main'"
		echo "export VAULT_PBS_TEST_SECRET=$(secret main)"
		echo "export VAULT_PBS_TEST_OTHER_TOKEN='vault@pbs!other'"
		echo "export VAULT_PBS_TEST_OTHER_SECRET=$(secret other)"
		echo "export VAULT_PBS_TEST_NONE_TOKEN='vault@pbs!none'"
		echo "export VAULT_PBS_TEST_NONE_SECRET=$(secret none)"
		echo "export VAULT_PBS_TEST_USER=vault@pbs"
		echo "export VAULT_PBS_TEST_PASSWORD='$password'"
		echo "export VAULT_PBS_TEST_FINGERPRINT=$($manager cert info | sed -n 's/^Fingerprint (sha256): //p')"
	} >/root/pbs-test.env.new
	# A token can use only rights that its user has, too.
	$manager acl update /datastore/$store DatastorePowerUser --auth-id 'vault@pbs'
	$manager acl update /datastore/$store DatastorePowerUser --auth-id 'vault@pbs!main'
	$manager acl update /datastore/$store DatastoreBackup --auth-id 'vault@pbs!other'
	mv /root/pbs-test.env.new /root/pbs-test.env
fi
echo "Proxmox Backup Server $($manager version | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1) is ready on port 8007."
