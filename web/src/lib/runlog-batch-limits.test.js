import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'

import { RUN_LOG_BATCH_MAX_IDS } from './api.js'

// The daemon's run-log batch limits are generated into the shape contract
// from handlers.MaxRunLogBatchIDs and MaxRunLogBatchLines (#915), so the
// client's copy can't drift from the Go constant.
const contract = JSON.parse(readFileSync(new URL('../../../tests/contracts/daemon-shapes.json', import.meta.url), 'utf8'))

describe('run-log batch limits (#915)', () => {
  it('asks for no more ids per request than the daemon accepts', () => {
    expect(RUN_LOG_BATCH_MAX_IDS).toBe(contract.limits.run_logs_batch_max_ids)
  })
})
