# Grafana dashboard

`automuteus-dashboard.json` is the bot fleet dashboard as Grafana exports it: a v2 dashboard
resource (`apiVersion`, `kind`, `metadata`, `spec`). Grafana 13 rejects the bare `spec` on its own.

Import: Dashboards → New → Import → paste the JSON. `metadata.name` is the dashboard's
identifier, so importing over a dashboard with the same one replaces it. Pick your Prometheus datasource
in the **Datasource** dropdown at the top; the **Job** dropdown is populated from
`automuteus_active_games` and defaults to `automuteus-bot`.

Every panel uses `job=~"$job"`, so the token provider (which registers the same
collectors with zero values) never dilutes the numbers.

## Counting games

`automuteus_active_games` is per process, and twin pods (`automuteus-bot-N` and
`automuteus-bot-N+10`) both subscribe to every game on their shared shards. Summing
the gauge across the fleet therefore counts every game twice. The dashboard takes
the max per shard group instead, using the last digit of the pod ordinal as the
group. If `SHARD_GROUPS` ever changes from 10, update the `label_replace` regex in
the Active Games panels.

## Rows

- **Overview** – twelve stat tiles. The second line is the "should be zero" line.
- **Games** – distinct games per shard group, raw subscriptions per pod, start/end rates, end reasons.
- **Mute / Deafen** – throughput and failures by route, failure ratio, batch
  duration percentiles + heatmap, capture-client task results, worker fallbacks.
- **Discord API** – 429s per pod, message operations by type.
- **Multi-Process Coordination** – handovers, adoptions, lease waits/losses.
- **Redis Locks** – locks that outlived their TTL and locks given up, by the function that took
  them, plus attempts by kind of lock. A call site showing up in the first two is one to fix.
- **Worker Bots** – servers per worker bot, and how much of Discord's 100-server limit each
  unverified worker has used.
- **Reminders** – status-message reminders shown and dismissed, by kind.
- **Process Health** – CPU, RSS, goroutines, GC pause per pod. Collapsed and
  empty by default: the Alloy collector in `infra/monitoring/values.yaml` only
  keeps the metrics its first rule names. To populate it, add these to that rule's regex:

  ```
  go_goroutines|go_gc_duration_seconds|process_cpu_seconds_total|process_resident_memory_bytes|process_start_time_seconds
  ```

  That adds roughly nine series per pod, about 180 at 20 pods.

## What the collector leaves out

The collector forwards only part of what the pods export (see `monitoring/README.md` in the
infra repo), and the panels are written for that:

- Histogram buckets come from pods 0 and 19 only, so the batch duration panels sample two
  shard groups. Use `_count` and `_sum`, which come from every pod, for fleet totals.
- The worker gauges come from pod 0 only, so read them with `max by (worker)`.
- The lock wait and hold histograms are not forwarded. Read them on a pod:
  `kubectl exec -n automuteus-bot automuteus-bot-0 -- wget -qO- localhost:2112/metrics`.
- A new metric is not forwarded until it is named in the collector's first rule.

Process restarts are drawn as annotations, detected as counter resets of
`automuteus_games_started_total`.
