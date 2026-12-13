<script>
  /**
   * ContainerOrderOptions – Job-level Container Options (#798).
   *
   * Props (all bindable):
   * - containerOrder: 'unraid' | 'custom'
   * - respectAutostartDelays: boolean
   * - defaultStopTimeout: number of seconds, 0 = Docker's default
   */
  import Switch from './Switch.svelte'
  import Tooltip from './Tooltip.svelte'
  import { cardClass } from '../lib/selectable.js'
  import { MAX_STOP_TIMEOUT_SECONDS } from '../lib/jobForm.js'

  let {
    containerOrder = $bindable('unraid'),
    respectAutostartDelays = $bindable(true),
    defaultStopTimeout = $bindable(0),
  } = $props()

  const uid = $props.id()

  const orders = [
    {
      value: 'unraid',
      label: 'Unraid Docker tab',
      description:
        'Start containers in the order shown on the Docker tab and stop them in reverse. Containers not on the tab run last, alphabetically.',
    },
    {
      value: 'custom',
      label: 'Job item order',
      description: 'Start containers in the order they are listed in this Job and stop them in reverse.',
    },
  ]

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setTimeoutValue(e) {
    const n = Number.parseInt(e.currentTarget.value, 10)
    defaultStopTimeout = Number.isFinite(n) ? Math.min(Math.max(n, 0), MAX_STOP_TIMEOUT_SECONDS) : 0
    e.currentTarget.value = String(defaultStopTimeout)
  }
</script>

<div class="space-y-4">
  <div role="radiogroup" aria-labelledby="{uid}-order-title">
    <span class="block text-sm font-medium text-text mb-2">
      <span id="{uid}-order-title">Container Order</span>
      <Tooltip
        label="Container Order"
        text="Sets the order Vault stops and restarts containers. The Unraid order reads userprefs.cfg on the flash drive."
      />
    </span>
    <div class="grid grid-cols-1 sm:grid-cols-2 gap-2">
      {#each orders as order (order.value)}
        <label class={cardClass(containerOrder === order.value)}>
          <input
            type="radio"
            name="{uid}-container-order"
            value={order.value}
            bind:group={containerOrder}
            class="sr-only"
          />
          <span class="block text-sm font-medium text-text">{order.label}</span>
          <span class="block text-xs text-text-dim mt-0.5">{order.description}</span>
        </label>
      {/each}
    </div>
    {#if containerOrder === 'unraid'}
      <p class="text-xs text-text-dim mt-1.5">
        If the Docker tab order cannot be read, such as on a server that is not running Unraid, the run falls back to the Job
        item order and says so in the run log.
      </p>
    {/if}
  </div>

  <div class="flex items-start gap-3">
    <Switch native bind:checked={respectAutostartDelays} label="Respect Unraid autostart delays" class="mt-0.5" />
    <div>
      <p class="text-sm text-text">Respect Unraid autostart delays</p>
      <p class="text-xs text-text-dim mt-0.5">
        After restarting a container it stopped, Vault waits for the delay set on the Docker tab (up to 5 minutes) before
        starting the next one, so databases and VPNs are up before the containers that need them. No wait follows the last
        container.
      </p>
    </div>
  </div>

  <div>
    <label for="{uid}-stop-timeout" class="block text-sm font-medium text-text-muted mb-1.5">Default stop timeout (seconds)</label>
    <input
      id="{uid}-stop-timeout"
      type="number"
      inputmode="numeric"
      min="0"
      max={MAX_STOP_TIMEOUT_SECONDS}
      step="1"
      value={defaultStopTimeout}
      onchange={setTimeoutValue}
      aria-describedby="{uid}-stop-timeout-help"
      class="w-32 px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
    />
    <p id="{uid}-stop-timeout-help" class="text-xs text-text-dim mt-1">
      How long a container may take to shut down cleanly before Docker forces it. 0 uses Docker's own default (usually 10
      seconds). A container's own setting overrides this.
    </p>
  </div>
</div>
