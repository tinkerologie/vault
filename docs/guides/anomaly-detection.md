# Anomaly Detection & Insights

Vault examines each backup for changes in size, duration, and other data. It also detects repeated failures and estimates when a storage destination will run out of space.

Anomaly detection is on by default. Vault examines the data after each backup.

---

## What it detects

Vault runs five detectors:

| Detector                | Watches                               | Example signal                                                                           |
| ----------------------- | ------------------------------------- | ---------------------------------------------------------------------------------------- |
| **Size drift**          | Backup size vs. the job's normal size | A backup that's 6× larger than usual, or shrank to under half (possible data loss)       |
| **Duration drift**      | How long a run takes vs. normal       | A run that took far longer than the job's typical time                                   |
| **Reliability**         | Run outcomes over time                | A streak of consecutive failures, or a verify check that flipped from passing to failing |
| **Capacity trajectory** | Free space on each destination        | A destination projected to run out of space soon                                         |
| **Database Dump size**  | Each container's Database Dump size   | A dump under half its usual size, or a dump of 64 KiB or more that falls below 1 KiB     |

The **Database Dump size** detector (`db_dump_size_drop`) judges each container item against its own history. After 10 earlier dumps, it raises a critical anomaly when a dump is under half the median of the last 10. Without that history, it still raises one at once when the previous dump was at least 64 KiB and the new one is under 1 KiB. A failed dump is not a size sample: it makes the run a Partial Backup instead. A dump from a run that does not count (see [What counts as a "run"?](#what-counts-as-a-run)), such as a cancelled run, is neither judged nor used as history.

Vault uses the median, median absolute deviation, and Iglewicz–Hoaglin modified z-score for size and duration. One unusual run has little effect on the baseline. Vault also uses fixed rules. For example, a value more than five times the median can cause an anomaly.

### How Critical and Warning are decided

For size and duration, Vault compares each run with the median of the job's recent runs. The **variation score** (the modified z-score) says how far the run is from the median, measured in the job's usual run-to-run variation. The threshold **k** depends on the sensitivity: 2.5 for Strict, 3.5 for Balanced and 5 for Permissive.

| Rule               | Severity | When it fires                                                    |
| ------------------ | -------- | ---------------------------------------------------------------- |
| Variation score    | Critical | The score is at least 2k (7 at Balanced)                         |
| Variation score    | Warning  | The score is above k (3.5 at Balanced)                           |
| Growth             | Warning  | The size or duration is more than 5× the median; never Critical  |
| Shrink (size only) | Critical | The backup is under half the median, which can mean missing data |

Severity follows the variation score, not the size of the change. A job whose runs barely vary can be Critical for an 11% change, while a job that varies a lot stays at Warning for a 10× jump.

The Anomalies page shows a reason line under each size, duration and Database Dump anomaly that names the rule and its threshold, for example _Critical: 7.42× the usual variation for this job (Critical starts at 7×)._ Vault judges each run against the sensitivity in force for that job, including a per-job override.

An open anomaly's severity never goes down. When a later run fires the same anomaly, its summary and numbers show that latest run. If an earlier run set a higher severity, the reason line says so and the details show that run's **highest variation score**.

---

## The "Learning baseline (N/10)" period

The **Jobs** page shows **`Learning baseline (N/10)`** for a new job. An existing job can also show this label after an upgrade.

### What it means

Vault uses data from finished runs to identify changes in backup size or duration. The label shows the number of finished runs out of ten.

- **`Learning baseline (0/10)`** — brand-new job, nothing learned yet.
- **`Learning baseline (7/10)`** — Vault has data for seven runs. Three more runs are necessary.
- **Label disappears** — the job has 10 finished runs and **size & duration drift detection is now active**.

### How long does it take?

Ten finished runs are necessary. The time to collect those runs depends on the job schedule.

| Job schedule            | Approximate time to a full baseline |
| ----------------------- | ----------------------------------- |
| Hourly                  | ~10 hours                           |
| Daily (the common case) | ~10 days                            |
| Weekly                  | ~10 weeks                           |
| Manual / "Run Now"      | As fast as you run it 10 times      |

You can speed this up by running the job manually with **Run Now** — each manual run counts toward the 10.

### What counts as a "run"?

Vault counts a finished backup run that recorded a Restore Point and backed up every item: a successful run, or a partial run whose only problems were a failed secondary Destination or skipped files. Each run is judged against the ten most recent such runs before it, and the baseline changes as the data changes. After an upgrade from a version that also counted cancelled and failed runs, Vault rebuilds the baseline from the runs that count, so a job can briefly show **Learning baseline** again.

Vault does not judge, or add to the baseline, a cancelled run, a failed run, a run in which an item failed, or a run that recorded no Restore Point. Such a run measured nothing about the job, so cancelling a run never raises a size, duration or Database Dump anomaly. Failed runs still count towards the consecutive-failure check. A stalled run that Vault cancels sends a stalled-backup notification instead.

### Two thresholds, explained

- After **3** finished runs, Vault creates a provisional baseline (this is when the counter starts showing `3/10`, `4/10`, … instead of `0/10`).
- At **10** finished runs, size & duration drift detection switches on and the label clears.

### What still works _during_ learning

Not everything waits for the baseline:

- **Reliability detection.** Vault can report consecutive failures or a change from successful to failed verification before it has a baseline.
- **Capacity trajectory** is per-destination (not per-job). Vault uses approximately 14 daily capacity samples to estimate when the destination will run out of space.

Ten finished runs are necessary to detect changes in size and duration.

---

## Sensitivity

Each job can be **Strict**, **Balanced** (default), or **Permissive**. This controls how far a run has to deviate before it's flagged.

| Sensitivity    | Behavior                                             |
| -------------- | ---------------------------------------------------- |
| **Strict**     | Flags small deviations — most sensitive, more alerts |
| **Balanced**   | Moderate threshold — recommended for most users      |
| **Permissive** | Only flags large deviations — fewest alerts          |

- Set the **global default** under **Settings → Engine → Anomaly Detection → Default sensitivity**.
- Override it **per job** on the job's edit form (**Advanced → Anomaly sensitivity**). Leave it on **`(default)`** to follow the global setting.

Changes take effect on the next evaluation — no daemon restart needed.

---

## Where anomalies show up

| Surface             | What you see                                                                     |
| ------------------- | -------------------------------------------------------------------------------- |
| **Dashboard**       | An **Anomalies** card listing open issues (or "All clear")                       |
| **Jobs / History**  | A coloured severity badge on affected job and run rows                           |
| **/anomalies page** | The full list with filters (state, severity, scope, time) and bulk actions       |
| **Notifications**   | Alerts on every Notification Channel subscribed to Anomalies (configurable)      |
| **MCP**             | `list_anomalies` / `get_anomaly` / `acknowledge_anomaly` tools for AI assistants |

Each anomaly message describes the difference between the result and the expected result.

- **Duration:** _This backup took 4m 23s, about 1.2× its usual 3m 40s._
- **Size (growth):** _This backup grew to 20 GB, about 5× its usual 4 GB._
- **Size (shrinkage):** _This backup shrank to 1.8 GB, only 45% of its usual 4 GB — this can signal missing or corrupted data._
- **Reliability:** _This backup has failed 3 runs in a row and needs attention._
- **Capacity:** _Storage "backups" uses 12 GB more each day. At this rate, it will run out of space in approximately 6 days._

Notifications show the same sentence plus a short line of context (e.g. _Based on the last 10 samples_) instead of a raw JSON blob. The precise statistics (z-score, growth factor, window size, and the rule, k and sensitivity that set the severity) are still available in the structured `details` field via the API and MCP. On the Anomalies page, open an anomaly to see them as labelled fields (Observed, Usual, Change, Variation score, Runs compared); **Copy raw JSON** copies the unchanged `details` for a bug report.

---

## Lifecycle: resolve, acknowledge, mark-expected

- Vault closes a job's info and warning anomalies when a later run of that job raises no anomaly at all. A run that raises any anomaly keeps the earlier ones open, and so does a detector that fails on that run. Destination anomalies, such as low space, are not closed by a job's run.
- Vault closes a destination's anomalies, including a critical low-space alert, when the 5-minute capacity check scores that destination and no longer raises them, for example after free space recovers. A check that can't score the destination, such as one with fewer than 14 samples since its disk was resized, or a detector that fails, keeps them open. A job's run never closes destination anomalies.
- Vault keeps a job's critical anomalies open until you acknowledge them. The exception is a size, duration or Database Dump anomaly whose evidence is a run that does not count, such as one an older Vault raised for a cancelled run: the job's next run closes it, whatever its severity.
- **Dismiss** clears this alert once. A later run with the same change can raise it again.
- If you expect a change, select **Mark expected** (the row's **Expected** button). Vault learns that this level is normal and adjusts the threshold for that signal, so similar runs aren't flagged.

---

## Notifications

By default, only **critical** anomalies notify (to avoid noise). Configure under **Settings → Engine → Anomaly Detection → Notify minimum severity** (`Info`, `Warning`, or `Critical`).

- Vault suppresses repeat notifications for the same open anomaly.
- If you dismiss a low-space anomaly and the destination is still low on space, a later check can raise a new anomaly and send another notification.
- Per-job overrides: add `anomaly:critical`, `anomaly:warning`, or `anomaly:any` to a job's notify settings to force anomaly alerts for that job regardless of the global threshold.

---

## Turning it off

To disable anomaly detection entirely, toggle **Settings → Engine → Anomaly Detection → Anomaly detection enabled** off. Existing anomalies are kept but no new ones are raised and the background evaluator stops. Resolved/acknowledged anomalies older than 90 days are pruned automatically.

---

## FAQ

**Why does my job still say "Learning baseline" after a week?**
Ten finished runs are necessary. A weekly job takes ~10 weeks. Run it manually a few times to reach the baseline sooner.

**I marked something expected but it alerted again — why?**
"Mark expected" raises the floor for that exact signal/fingerprint. A _different_ anomaly (e.g. a duration spike vs. the size growth you marked) is tracked separately and can still fire.

**Will detection slow my backups down?**
No. Vault examines the run on a separate worker after it records the result. This does not block the backup or the next job.
