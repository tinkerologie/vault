<script>
  // Binds JobChannelPicker's selection so tests can read what a Job would save.
  import JobChannelPicker from '../components/notifications/JobChannelPicker.svelte'

  /** @type {{ initial?: number[], onvalue?: (ids: number[]) => void }} */
  let { initial = [], onvalue = () => {} } = $props()
  // svelte-ignore state_referenced_locally
  let selected = $state([...initial])
  $effect(() => onvalue($state.snapshot(selected)))
</script>

<JobChannelPicker bind:selected />
