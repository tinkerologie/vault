import { describe, expect, it } from 'vitest'
import { anomalyReason, anomalyFacts, detectorLabel, metricLabel } from './anomalyReason.js'

const row = (over = {}, details = {}) => ({
  detector: 'duration_drift',
  metric: 'duration_seconds',
  severity: 'warning',
  observed: 265,
  expected: 199,
  details: JSON.stringify(details),
  ...over,
})

describe('anomalyReason', () => {
  it('names the z-score rule and the Critical threshold', () => {
    const a = row({ severity: 'critical' }, { rule: 'mad_z', z_score: 7.42, k: 3.5, sensitivity: 'balanced' })
    expect(anomalyReason(a)).toBe('Critical: 7.42× the usual variation for this job (Critical starts at 7×).')
  })

  it('names the z-score rule and both thresholds for a Warning', () => {
    const a = row({}, { rule: 'mad_z', z_score: 4.42, k: 3.5 })
    expect(anomalyReason(a)).toBe('Warning: 4.42× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')
  })

  it('never rounds a score up to the threshold it missed', () => {
    const a = row({}, { rule: 'mad_z', z_score: 6.997, k: 3.5 })
    expect(anomalyReason(row({}, { rule: 'mad_z', z_score: 4.35, k: 3.5 }))).toMatch(/^Warning: 4\.35× /)
    expect(anomalyReason(a)).toBe('Warning: 6.99× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')
  })

  // Readings as stored: the detector classifies the full-precision z, then
  // rounds z_score to two places and records the severity it gave (#924).
  describe('at a threshold after the server rounds z_score', () => {
    const stored = (severity, z, ruleSeverity) => row({ severity }, { rule: 'mad_z', z_score: z, k: 3.5, rule_severity: ruleSeverity })

    it('reads a first Warning at z 3.501 (stored as 3.5) as just over the Warning threshold, not held', () => {
      expect(anomalyReason(stored('warning', 3.5, 'warning')))
        .toBe('Warning: just over 3.5× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')
    })

    it('reads a Warning at z 6.999 (stored as 7) as just under the Critical threshold', () => {
      expect(anomalyReason(stored('warning', 7, 'warning')))
        .toBe('Warning: just under 7× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')
    })

    it('reads a Critical at exactly 7 as reaching it', () => {
      expect(anomalyReason(stored('critical', 7, 'critical')))
        .toBe('Critical: 7× the usual variation for this job (Critical starts at 7×).')
    })

    it('uses the recorded severity to tell a held Critical from a new one', () => {
      expect(anomalyReason(stored('critical', 7, 'warning')))
        .toBe('Critical: set by an earlier run. Latest run: just under 7× the usual variation for this job (Critical starts at 7×).')
    })

    it('labels the variation score the same way in the details', () => {
      expect(anomalyFacts(stored('warning', 3.5, 'warning'))).toContainEqual({ label: 'Variation score', value: 'just over 3.5 (Warning above 3.5, Critical at 7)' })
      expect(anomalyFacts(stored('warning', 7, 'warning'))).toContainEqual({ label: 'Variation score', value: 'just under 7 (Warning above 3.5, Critical at 7)' })
    })

    it('keeps the real score for a Warning another rule raised (growth, not the variation score)', () => {
      const growth = row({ severity: 'warning' }, { rule: 'growth_multiplier', z_score: 2.82, k: 3.5, growth_factor: 5.05, rule_severity: 'warning' })
      expect(anomalyFacts(growth)).toContainEqual({ label: 'Variation score', value: '2.82 (Warning above 3.5, Critical at 7)' })
      expect(anomalyReason(growth)).not.toMatch(/just over|just under/)
      expect(anomalyFacts(stored('warning', 6.997, 'warning'))).toContainEqual({ label: 'Variation score', value: '6.99 (Warning above 3.5, Critical at 7)' })
    })
  })

  it('uses the recorded k, not a hard-coded one', () => {
    const a = row({ severity: 'critical' }, { rule: 'mad_z', z_score: 5.2, k: 2.5, sensitivity: 'strict' })
    expect(anomalyReason(a)).toBe('Critical: 5.2× the usual variation for this job (Critical starts at 5×).')
  })

  it('names the growth rule when only it fired', () => {
    expect(anomalyReason(row({}, { rule: 'growth_multiplier', z_score: 0, growth_factor: 6.2, k: 3.5 })))
      .toBe('Warning: more than 5× the usual duration (this run took 6.2×).')
    expect(anomalyReason(row({ detector: 'size_drift', metric: 'total_bytes' }, { rule: 'growth_multiplier', growth_factor: 10.16, k: 3.5 })))
      .toBe('Warning: more than 5× the usual size (this run was 10.2×).')
  })

  it('explains a shrink', () => {
    const a = row({ detector: 'size_drift', metric: 'total_bytes_low', severity: 'critical' }, { rule: 'shrink', growth_factor: 0.3, k: 3.5 })
    expect(anomalyReason(a)).toBe('Critical: the backup shrank below half its usual size, which can mean missing data.')
  })

  it('explains a stalled, cancelled run', () => {
    const a = row({ severity: 'critical' }, { rule: 'stall', z_score: 4, k: 3.5 })
    expect(anomalyReason(a)).toBe('Critical: the run was cancelled well past its usual duration, so it likely stalled or timed out.')
  })

  it('explains a Database Dump drop', () => {
    expect(anomalyReason(row({ detector: 'db_dump_size_drop', metric: 'db_dump_bytes', severity: 'critical' }, { rule: 'rolling_median' })))
      .toBe('Critical: the Database Dump shrank below half its usual size, so it may be empty or truncated.')
    expect(anomalyReason(row({ detector: 'db_dump_size_drop', metric: 'db_dump_bytes', severity: 'critical' }, { rule: 'cold_start_collapse' })))
      .toBe('Critical: the Database Dump fell from real data to almost nothing, so it may be empty or truncated.')
  })

  it('explains a severity held from an earlier run', () => {
    const a = row({ severity: 'critical' }, { rule: 'mad_z', z_score: 4.42, k: 3.5, peak_z: 7.42, peak_rule: 'mad_z', peak_k: 3.5 })
    expect(anomalyReason(a)).toBe('Critical: an earlier run reached 7.42× the usual variation for this job (Critical starts at 7×). Latest run: 4.42×.')
  })

  it('says a held severity came from an earlier run when its numbers are not recorded', () => {
    const a = row({ severity: 'critical' }, { rule: 'mad_z', z_score: 4.42, k: 3.5 })
    expect(anomalyReason(a)).toBe('Critical: set by an earlier run. Latest run: 4.42× the usual variation for this job (Critical starts at 7×).')
  })

  it('says only that an earlier run set it when nothing else is recorded', () => {
    expect(anomalyReason(row({ severity: 'critical' }, { rule: 'growth_multiplier', z_score: 0, growth_factor: 6 })))
      .toBe('Critical: set by an earlier run.')
    expect(anomalyReason(row({}, { rule: 'mad_z', z_score: 2, k: 3.5 })))
      .toBe('Warning: set by an earlier run. Latest run: 2× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')
  })

  it('falls back without numbers for a legacy row', () => {
    expect(anomalyReason(row({}, { z_score: 7.42, growth_factor: 1.11, window_size: 10 }))).toBe("Above this job's usual range.")
    expect(anomalyReason(row({ details: 'not json' }))).toBe("Above this job's usual range.")
    expect(anomalyReason(row({ details: '' }))).toBe("Above this job's usual range.")
  })

  it('gives no reason line for detectors whose summary already says why', () => {
    expect(anomalyReason(row({ detector: 'reliability', metric: 'failure_streak' }, { streak: 3 }))).toBe('')
    expect(anomalyReason(null)).toBe('')
    expect(anomalyReason(row({ detector: 'db_dump_size_drop', metric: 'db_dump_bytes' }, {}))).toBe('')
    expect(anomalyReason(row({ detector: 'size_drift', metric: 'total_bytes_low' }, {}))).toBe("Below this job's usual range.")
  })
})

describe('detector and metric labels', () => {
  it.each([
    ['size_drift', 'Backup size'],
    ['duration_drift', 'Backup duration'],
    ['db_dump_size_drop', 'Database Dump size'],
    ['capacity_trajectory', 'Destination free space'],
    ['restore_drill_failed', 'Restore Drill'],
    ['reliability', 'Backup reliability'],
    ['mystery_code', 'mystery_code'],
  ])('labels detector %s', (code, label) => expect(detectorLabel(code)).toBe(label))

  it.each([
    ['total_bytes', 'Size'],
    ['total_bytes_low', 'Size'],
    ['duration_seconds', 'Duration'],
    ['db_dump_bytes', 'Database Dump size'],
    ['free_bytes_eta_days', 'Days until full'],
    ['free_bytes_low', 'Free space'],
    ['failure_streak', 'Failed runs in a row'],
    ['verify_outcome', 'Verification result'],
    ['restore_drill', 'Failed Database Dumps'],
    ['mystery_metric', 'mystery_metric'],
  ])('labels metric %s', (code, label) => expect(metricLabel(code)).toBe(label))
})

describe('anomalyFacts', () => {
  it('lists the labelled fields of a duration Anomaly', () => {
    const a = row({}, { rule: 'mad_z', z_score: 4.42, growth_factor: 1.33, window_size: 20, k: 3.5 })
    expect(anomalyFacts(a)).toEqual([
      { label: 'Measured', value: 'Duration' },
      { label: 'Observed', value: '4m 25s' },
      { label: 'Usual (median of the last 20 runs)', value: '3m 19s' },
      { label: 'Change', value: '+33%' },
      { label: 'Variation score', value: '4.42 (Warning above 3.5, Critical at 7)' },
      { label: 'Runs compared', value: '20' },
    ])
  })

  it('shows a large change as a multiple, a held peak, and bytes', () => {
    const a = row({ detector: 'size_drift', metric: 'total_bytes', observed: 1073741824, expected: 104857600 },
      { rule: 'growth_multiplier', z_score: 0, growth_factor: 10.24, peak_z: 7.42 })
    expect(anomalyFacts(a)).toEqual([
      { label: 'Measured', value: 'Size' },
      { label: 'Observed', value: '1 GB' },
      { label: 'Usual', value: '100 MB' },
      { label: 'Change', value: '10.2×' },
      { label: 'Highest variation score', value: '7.42 (an earlier run)' },
    ])
  })

  it('formats shrinks, days and plain numbers, and skips what is missing', () => {
    expect(anomalyFacts(row({ metric: 'total_bytes_low', observed: 30, expected: 100 }, { growth_factor: 0.3 })))
      .toContainEqual({ label: 'Change', value: '−70%' })
    expect(anomalyFacts(row({ detector: 'capacity_trajectory', metric: 'free_bytes_eta_days', observed: 4.26, expected: 14 }, {})))
      .toEqual([
        { label: 'Measured', value: 'Days until full' },
        { label: 'Observed', value: '4.3 days' },
        { label: 'Usual', value: '14 days' },
      ])
    expect(anomalyFacts(row({ detector: 'reliability', metric: 'failure_streak', observed: 3, expected: null, details: '' })))
      .toEqual([
        { label: 'Measured', value: 'Failed runs in a row' },
        { label: 'Observed', value: '3' },
      ])
  })
})
