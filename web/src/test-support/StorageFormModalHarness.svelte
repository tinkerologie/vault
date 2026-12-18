<script>
  // Hosts StorageForm in the shared Modal, as the Storage page and the Jobs
  // wizard do, so tests can check where its actions render (#883).
  import Modal from '../components/Modal.svelte'
  import StorageForm from '../components/StorageForm.svelte'

  /** @type {{ stickyActions?: boolean, onsaved?: (dest: unknown) => void, oncancel?: () => void }} */
  let { stickyActions = true, onsaved = () => {}, oncancel = () => {} } = $props()
</script>

<Modal show title="Add Storage" size="lg">
  <StorageForm {stickyActions} {onsaved} {oncancel} />
</Modal>
