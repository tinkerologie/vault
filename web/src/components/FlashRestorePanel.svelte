<script>
  // Flash Drive restore paths in the Restore wizard (#797). Vault never
  // restores a Flash Drive Backup onto the running boot drive, so the wizard
  // offers a bootable/config ZIP download or an extraction to a staging or
  // custom folder (chosen below with the destination and file list), plus a
  // single-file download.
  import { api } from '../lib/api.js'
  import { FLASH_SCOPE_CONFIG } from '../lib/flash.js'
  import Switch from './Switch.svelte'
  import InlineSpinner from './InlineSpinner.svelte'
  import FlashRestoreChecklist from './FlashRestoreChecklist.svelte'

  /**
   * @type {{
   *   pointId: number,
   *   itemName: string,
   *   scope?: string,
   *   passphrase?: string,
   *   disableAutostart?: boolean,
   *   onautostartchange?: (next: boolean) => void,
   *   selectedFile?: string | null,
   * }}
   */
  let {
    pointId,
    itemName,
    scope = 'full',
    passphrase = '',
    disableAutostart = true,
    onautostartchange = () => {},
    selectedFile = null,
  } = $props()

  const uid = $props.id()
  let busy = $state('')
  let message = $state('')
  let error = $state('')

  let isConfig = $derived(scope === FLASH_SCOPE_CONFIG)
  let zipLabel = $derived(isConfig ? 'Download Config ZIP' : 'Download Bootable ZIP')

  function save({ blob, filename }) {
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = filename
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  }

  async function download(kind) {
    if (busy) return
    busy = kind
    message = ''
    error = ''
    const body = { item: itemName, disable_autostart: disableAutostart }
    if (passphrase) body.passphrase = passphrase
    try {
      const file = kind === 'zip'
        ? await api.downloadFlashZip(pointId, body)
        : await api.downloadFlashFile(pointId, { ...body, path: selectedFile })
      save(file)
      message = `Downloaded ${file.filename}.`
    } catch (e) {
      error = e?.message || 'The download failed.'
    } finally {
      busy = ''
    }
  }
</script>

<div class="space-y-4" data-flash-restore>
  <div class="bg-info/10 border border-info/30 rounded-xl p-4">
    <p class="text-sm font-medium text-text">This is a Flash Drive Backup</p>
    <p class="text-xs text-text-muted mt-1">
      Vault never restores it onto the running boot drive (<code class="font-mono">/boot</code>): overwriting a live boot drive can
      leave the server unable to boot. Choose one of these safe paths instead.
    </p>
  </div>

  <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
    <div class="bg-surface-1 border border-border rounded-lg p-4 space-y-2">
      <p class="text-sm font-medium text-text">{zipLabel}</p>
      <p class="text-xs text-text-muted">
        {#if isConfig}
          A ZIP of <code class="font-mono">config/</code> to copy onto a flash drive prepared with the Unraid USB Flash Creator.
        {:else}
          A ZIP you can write to a new flash drive with the Unraid USB Flash Creator (choose its local ZIP option).
        {/if}
      </p>
      <button type="button" class="btn-primary text-sm inline-flex items-center gap-2" disabled={!!busy}
        aria-busy={busy === 'zip'} onclick={() => download('zip')} data-flash-zip>
        {#if busy === 'zip'}<InlineSpinner />{/if}
        {busy === 'zip' ? 'Preparing ZIP…' : zipLabel}
      </button>
    </div>

    <div class="bg-surface-1 border border-border rounded-lg p-4 space-y-2">
      <p class="text-sm font-medium text-text">Extract to Staging / Custom Path</p>
      <p class="text-xs text-text-muted">
        Choose a folder under <code class="font-mono">/mnt</code> or <code class="font-mono">/tmp</code> as the custom destination below,
        then restore everything or pick files in the list. Files keep the flash drive's layout{isConfig ? ', under config/' : ''}.
      </p>
      <button type="button" class="btn-secondary text-sm inline-flex items-center gap-2" disabled={!!busy || !selectedFile}
        aria-busy={busy === 'file'} aria-describedby="{uid}-file-hint" onclick={() => download('file')} data-flash-file>
        {#if busy === 'file'}<InlineSpinner />{/if}
        {selectedFile ? `Download ${selectedFile}` : 'Download one file'}
      </button>
      <p id="{uid}-file-hint" class="text-2xs text-text-dim">
        {selectedFile ? 'Downloads just this file.' : 'Pick exactly one file in the list below to download it on its own.'}
      </p>
    </div>
  </div>

  <div class="flex items-start gap-3">
    <Switch checked={disableAutostart} onchange={(next) => onautostartchange(next)} label="Set startArray to no in config/disk.cfg"
      aria-describedby="{uid}-autostart-hint" data-flash-autostart />
    <div>
      <p class="text-sm text-text">Keep the array from starting automatically</p>
      <p id="{uid}-autostart-hint" class="text-xs text-text-muted">
        Sets <code class="font-mono">startArray="no"</code> in <code class="font-mono">config/disk.cfg</code> in the downloaded or extracted copy only.
      </p>
    </div>
  </div>

  <div aria-live="polite" class="text-xs">
    {#if message}<p class="text-success" data-flash-message>{message}</p>{/if}
    {#if error}<p class="text-danger" role="alert" data-flash-error>Download failed: {error}</p>{/if}
  </div>

  <FlashRestoreChecklist {disableAutostart} />
</div>
