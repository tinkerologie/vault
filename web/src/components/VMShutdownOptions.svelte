<script>
  /**
   * VMShutdownOptions – cold VM backup shutdown settings (#836).
   *
   * Props (all bindable):
   * - timeout: graceful shutdown timeout in seconds, 30-3600
   * - policy: 'force' | 'abort'
   */
  import Tooltip from './Tooltip.svelte'
  import { cardClass } from '../lib/selectable.js'

  const MIN = 30
  const MAX = 3600

  let { timeout = $bindable(300), policy = $bindable('force') } = $props()

  const uid = $props.id()
  let invalid = $state(false)

  const policies = [
    {
      value: 'force',
      label: 'Force power-off and continue',
      description: 'Vault powers the VM off, backs it up and starts it again. You get a warning and a notification naming the VM.',
    },
    {
      value: 'abort',
      label: 'Abort backup and notify',
      description: 'Vault does not power the VM off and backs nothing up for it. If the VM finishes shutting down soon after, Vault starts it again. The item fails, the failure notification says why, and Vault does not retry the run for this alone.',
    },
  ]

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setTimeoutValue(e) {
    const raw = e.currentTarget.value.trim()
    const n = Number(raw)
    invalid = raw === '' || !Number.isInteger(n) || n < MIN || n > MAX
    if (!invalid) timeout = n
  }
</script>

<div class="space-y-4">
  <div>
    <label for="{uid}-timeout" class="block text-sm font-medium text-text-muted mb-1.5">Graceful shutdown timeout (seconds)</label>
    <input
      id="{uid}-timeout"
      type="number"
      inputmode="numeric"
      min={MIN}
      max={MAX}
      step="1"
      value={timeout}
      onchange={setTimeoutValue}
      aria-invalid={invalid}
      aria-describedby="{uid}-timeout-help{invalid ? ` ${uid}-timeout-error` : ''}"
      class="w-32 px-3 py-2 max-lg:min-h-11 bg-surface-3 border rounded-lg text-sm text-text {invalid ? 'border-danger' : 'border-border'}"
    />
    {#if invalid}
      <p id="{uid}-timeout-error" class="text-xs text-danger mt-1" role="alert">
        Enter a whole number of seconds from {MIN} to {MAX}. Vault keeps {timeout} seconds until you do.
      </p>
    {/if}
    <p id="{uid}-timeout-help" class="text-xs text-text-dim mt-1">
      How long a cold backup waits for each running VM to shut down by itself. The default is 300 seconds (5 minutes).
    </p>
  </div>

  <div role="radiogroup" aria-labelledby="{uid}-policy-title">
    <span class="block text-sm font-medium text-text mb-2">
      <span id="{uid}-policy-title">If graceful shutdown fails</span>
      <Tooltip
        label="If graceful shutdown fails"
        text="Applies when the guest ignores the shutdown request or does not finish in time. Cancelling the backup never forces a VM off."
      />
    </span>
    <div class="grid grid-cols-1 sm:grid-cols-2 gap-2">
      {#each policies as option (option.value)}
        <label class={cardClass(policy === option.value)}>
          <input type="radio" name="{uid}-policy" value={option.value} bind:group={policy} class="sr-only" />
          <span class="block text-sm font-medium text-text">{option.label}</span>
          <span class="block text-xs text-text-dim mt-0.5">{option.description}</span>
        </label>
      {/each}
    </div>
  </div>
</div>
