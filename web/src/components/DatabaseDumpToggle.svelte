<script>
  /**
   * DatabaseDumpToggle – the per-container Database Dump opt-in (#259, #792).
   *
   * Props:
   * - name: container name, used in the accessible label
   * - kind: the database kind discovery detected (postgres, mysql, mariadb,
   *   mongodb, redis, valkey)
   * - checked: whether a Database Dump is requested
   * - onchange(enabled): called with the new value
   */
  let { name, kind, checked = false, onchange } = $props()

  const engines = {
    postgres: {
      label: 'PostgreSQL',
      what: 'an SQL dump (database.sql)',
      restore: 'Uses the credentials already in the container.',
    },
    mysql: {
      label: 'MySQL',
      what: 'an SQL dump (database.sql)',
      restore: 'Uses the credentials already in the container.',
    },
    mariadb: {
      label: 'MariaDB',
      what: 'an SQL dump (database.sql)',
      restore: 'Uses the credentials already in the container.',
    },
    mongodb: {
      label: 'MongoDB',
      what: 'a mongodump archive (database.archive), with the oplog on a replica set',
      restore:
        'Uses the root credentials in the container, or none if authentication is off. The password goes through a temporary file inside the container, never the command line.',
    },
    redis: {
      label: 'Redis',
      what: 'an RDB snapshot (database.rdb)',
      restore:
        'Uses the password in the container, if any. When the container uses AOF persistence, a restore keeps its AOF files and saves the snapshot beside the appdata instead.',
    },
    valkey: {
      label: 'Valkey',
      what: 'an RDB snapshot (database.rdb)',
      restore:
        'Uses the password in the container, if any. When the container uses AOF persistence, a restore keeps its AOF files and saves the snapshot beside the appdata instead.',
    },
  }

  let engine = $derived(
    engines[kind] ?? { label: kind, what: 'a Database Dump', restore: 'Uses the credentials already in the container.' },
  )
</script>

<label class="flex items-start gap-2.5 py-1 cursor-pointer">
  <input
    type="checkbox"
    {checked}
    aria-label={`Also save a ${engine.label} Database Dump for ${name}`}
    onchange={(e) => onchange(e.currentTarget.checked)}
    class="mt-0.5 w-4 h-4 rounded border-border bg-surface-3 text-vault-text focus:ring-2 focus:ring-vault/50"
  />
  <span class="text-xs">
    <span class="font-medium text-text">Also save a {engine.label} Database Dump</span>
    <span class="block text-text-dim mt-0.5">
      Saves {engine.what} with the server running, alongside the files below. Copying a database's files while it is
      writing can capture a torn state; a dump is always consistent. If the dump fails, the files are still backed up and
      the run is marked as a Partial Backup. {engine.restore}
    </span>
  </span>
</label>
