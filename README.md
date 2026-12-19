[![Community Project header](https://github.com/newrelic/open-source-office/raw/master/examples/categories/images/Community_Project.png)](https://github.com/newrelic/open-source-office/blob/master/examples/categories/index.md#category-community-project)

# New Relic Network Path Integration

## Overview

This integration enables monitoring of network paths via [mtr](https://github.com/smuzoey/go-mtr). It performs traceroute-like commands to configured targets and reports resulting performance data to New Relic.

### Features

- **Per-hop metrics**: Latency (avg/min/max), jitter, packet loss for each network hop
- **Aggregated path metrics**: Overall latency, packet loss, hop count, reachability
- **Geolocation data**: Country, city, ISP, ASN information for each hop (via [ip-api.com](https://ip-api.com/))
- **Multi-protocol support**: ICMP, TCP, and UDP probing
- **Custom tagging**: Tag targets and resulting metrics for easy filtering/alerting

## Requirements

### System Requirements

- **Operating System**: Linux, macOS
- **Privileges**: Raw socket capability (see [Deployment](#deployment))

### New Relic Requirements

- A New Relic account
- New Relic Infrastructure Agent installed and configured with a valid ingest (license) key

## This fork: running on a Mac, and deeper MTR detail

This fork (`dantectl/nri-net-path`) adds three things to the upstream OHI.

### 1. Unprivileged ICMP tracing on macOS

macOS lets any user open an ICMP datagram socket and still receives the Time
Exceeded replies a traceroute needs, so ICMP targets trace **without root or raw
sockets** (`pkg/tracer/icmp_dgram.go`). It is used automatically on macOS, or
anywhere with `ICMP_MODE=dgram` (`ICMP_MODE=raw` forces go-mtr). TCP and UDP
targets still need raw sockets (root or CAP_NET_RAW). Linux keeps go-mtr.

### 2. mtr-style measurement (the unprivileged tracer)

| What | Upstream (go-mtr path) | This tracer |
| --- | --- | --- |
| Probes per hop | `RETRIES`, default 3 | `RETRIES` cycles; the Mac install uses 10 |
| Loss per hop | highest per-probe value go-mtr reports | counted: received / sent |
| Routers per hop | first IP seen | every responder, most frequent first (`responders`, `responderCount`) |
| Std deviation | reported the variance | real standard deviation (fixed for go-mtr too) |
| Per-hop jitter | change in average latency from the previous hop | that, plus mtr's packet jitter `packetJitterMs` (Javg) and `packetJitterMaxMs` (Jmax) |
| End-to-end result | average of every hop's average | adds `destLatencyMs`, `destLossPercent`, `destJitterMs` from the destination hop |

New path attributes: `destLatencyMs`, `destLossPercent`, `destJitterMs`, `tracer`
(`icmp-dgram`, `go-mtr` or `tcp`), `probesPerHop`. New hop attributes:
`responders`, `responderCount`, `packetJitterMs`, `packetJitterMaxMs`. All
upstream attributes are unchanged.

Intermediate routers often rate-limit ICMP, so loss at a middle hop with none at
the destination is not path loss; use `destLossPercent` for the path.

### 3. Standalone mode: send to New Relic without the infrastructure agent

Set `NR_ACCOUNT_ID` and `NR_INGEST_KEY_FILE` (a mode-600 file holding a licence
or insert key; `NR_REGION=EU` for the EU) and the binary posts its events to the
Event API itself instead of printing them for the agent. Events land as custom
events `NetworkPathSample` and `NetworkPathHopSample` (same attributes, plus
`hostname`), not as `InfrastructureEvent`. The key is read from the file so it
never shows in a process list, plist or log.

Run it every minute on a Mac:

```bash
mkdir -p ~/.config/netpath && chmod 700 ~/.config/netpath
# put the key in ~/.config/netpath/ingest-key, then:
chmod 600 ~/.config/netpath/ingest-key
scripts/install-mac.sh <account-id>        # builds, writes the LaunchAgent, loads it
tail -f ~/Library/Logs/netpath.log
```

macOS Local Network privacy: under launchd, probes to LAN addresses fail with
`sendto: no route to host` until the binary is allowed in System Settings →
Privacy & Security → Local Network (internet targets are unaffected).

Targets live in `local/targets.yml` (gitignored; the script copies
`config/targets.mac.example.yml` if missing). Geo lookups are off by default in
the Mac install (they send every hop IP to ip-api.com over plain HTTP).

Queries:

```sql
FROM NetworkPathSample SELECT latest(destLatencyMs), latest(destLossPercent), latest(totalHops) FACET targetName SINCE 30 minutes ago
FROM NetworkPathHopSample SELECT latest(hopIp), latest(responders), latest(packetLossPercent), latest(avgLatencyMs), latest(stddevMs), latest(packetJitterMs) WHERE targetName = 'Google DNS' FACET hopNumber SINCE 5 minutes ago LIMIT 50
```

The upstream nerdpack (nr1-network-synthetics) queries `InfrastructureEvent`, so
it does not show standalone-mode data; swap `FROM InfrastructureEvent ... WHERE
summary = 'NetworkPathSample'` for `FROM NetworkPathSample`.


### Load-balanced paths (ECMP) and per-router stats

Many networks spread traffic over several equal-cost paths, choosing one per flow by hashing addresses,
protocol and ports. ICMP echo probes from one host all hash the same, so a normal trace follows one path and
the other routers at a hop never show up. Set `multipath: true` on a target (or `MULTIPATH=true` for all) to add
a second pass after the ICMP trace:

- UDP probes from an ordinary socket (no root), `MULTIPATH_FLOWS` flows (default 16). Each flow keeps one
  destination port for every TTL, so it traces one real route; different flows use different ports, so they
  spread across the equal-cost paths. Replies come back on the unprivileged ICMP socket and are matched by the
  quoted UDP header (source port, destination port = flow, length = TTL).
- Multipath passes never overlap ICMP passes (a shared lock), because a UDP burst trips routers' reply rate
  limits and would show up as false loss in another target's ICMP numbers.
- Per-router stats come from the flows only (one probe per flow per hop), so routers at a hop compare fairly.

New attributes and events:

| Where | Attributes |
|---|---|
| `NetworkPathSample` | `routeHash` (each hop's sorted router set; load balancing doesn't change it), `multipath`, `multipathFlows`, `routesFound`, `ecmpHops`, `maxPathWidth`, `destinationAsn`, `destinationAsName` |
| `NetworkPathHopSample` | `hopAsn`, `hopAsName`, `multipathProbes`, `multipathReplies` |
| `NetworkPathResponderSample` (new, one per router per hop) | `hopNumber`, `routerIp`, `routers`, `replies`, `flows`, `share`, `avgLatencyMs`, `minLatencyMs`, `maxLatencyMs`, `stddevMs`, `routerAsn`, `routerAsName`, `isDestination`, `tag.*` |

From one home connection this found 16 routes to 8.8.8.8 (up to 21 Google routers at one hop) and 14 to
1.1.1.1, where the ICMP-only trace showed one.

Cost: the extra probes make some routers rate-limit their replies a little more often, so intermediate-hop
loss rises slightly (destination loss and latency are unaffected). Leave multipath off for targets where you
only care about the single-connection view.

### ASN lookups without sending IPs anywhere

Set `ASN_DB` to a MaxMind GeoLite2-ASN file and every hop, router and destination gets its network
(`hopAsn`/`hopAsName` etc.). The lookup is local; no IP leaves the machine (unlike `GEOIP_ENABLE`, which calls
ip-api.com). The New Relic network agent already ships the file:

```bash
docker cp <network-agent-container>:/etc/network-agent/GeoLite2-ASN.mmdb ~/.config/netpath/
```

`scripts/install-mac.sh` points `ASN_DB` at `~/.config/netpath/GeoLite2-ASN.mmdb` by default.

## Installation

1. Download the appropriate binary from the [releases page](https://github.com/newrelic/nri-net-path/releases)

2. Copy the binary to the custom integrations directory:
   ```bash
   sudo cp nri-net-path /var/db/newrelic-infra/custom-integrations/
   sudo chmod +x /var/db/newrelic-infra/custom-integrations/nri-net-path
   ```

3. Grant network capabilities:
   ```bash
   sudo setcap cap_net_raw=+ep /var/db/newrelic-infra/custom-integrations/nri-net-path
   ```

4. Copy the configuration files:
   ```bash
   sudo cp nri-net-path-config.yml /etc/newrelic-infra/integrations.d/
   sudo cp targets.yml /etc/newrelic-infra/integrations.d/
   ```

5. Edit `targets.yml` to add your targets & optionally modify `nri-net-path-config.yml` with desired config.

6. Restart the Infrastructure Agent:
   ```bash
   sudo systemctl restart newrelic-infra
   ```

## Configuration

The integration uses two configuration files:

1. **`nri-net-path-config.yml`** - Integration config with environment variables
2. **`targets.yml`** - List of targets to monitor

### Integration Config

This file defines the integration for the New Relic Infrastructure agent:

```yaml
integrations:
  - name: nri-net-path
    interval: 60s  # Polling interval
    env:
      # Path to targets configuration file
      TARGETS_FILE: /etc/newrelic-infra/integrations.d/targets.yml

      # Trace settings
      MAX_HOPS: 30             # Maximum number of hops to trace (1-255)
      RETRIES: 3               # Number of probes per hop
      PROBE_TIMEOUT: "5s"      # Timeout for probe responses
      NEXT_HOP_WAIT: "100ms"   # Delay between probes (50-200ms recommended)
      MAX_UNREPLY: 8           # Consecutive non-responses (*) before abort
      MAX_CONCURRENCY: 10      # Maximum parallel traces

      # GeoIP settings
      GEOIP_ENABLE: "true"     # Enable IP geolocation lookups
```

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `TARGETS_FILE` | `/etc/newrelic-infra/integrations.d/targets.yml` | Path to targets configuration |
| `MAX_HOPS` | `30` | Maximum number of hops to trace (1-255) |
| `RETRIES` | `3` | Number of probes to send per hop |
| `PROBE_TIMEOUT` | `5s` | Timeout waiting for probe responses |
| `NEXT_HOP_WAIT` | `100ms` | Delay between consecutive probes |
| `MAX_UNREPLY` | `8` | Consecutive non-responses before aborting |
| `MAX_CONCURRENCY` | `10` | Maximum parallel target traces |
| `GEOIP_ENABLE` | `true` | Enable geolocation lookups via ip-api.com |

### Targets Configuration

```yaml
targets:
  # Basic ICMP target
  - host: "8.8.8.8"
    name: "Google DNS Primary"
    protocol: icmp
    tags:
      service: dns
      provider: google

  # TCP target with custom settings
  - host: "api.newrelic.com"
    name: "New Relic API"
    protocol: tcp
    port: 443
    max_hops: 20        # Override global max_hops
    retries: 5          # Override global retries
    tags:
      service: api
      environment: production

  # UDP target
  - host: "dns.cloudflare.com"
    name: "Cloudflare DNS"
    protocol: udp
    port: 53
    tags:
      service: dns
      provider: cloudflare

  # Disable a target temporarily
  - host: "example.com"
    name: "Example (Disabled)"
    enabled: false
```

### Target Fields

| Field | Required | Default | Description |
|-------|----------|---------|-------------|
| `host` | Yes | - | IP address or hostname to trace |
| `name` | No | Same as `host` | Display name for this target |
| `protocol` | No | `icmp` | Protocol: `icmp`, `tcp`, or `udp` |
| `port` | For TCP/UDP | - | Destination port for TCP/UDP |
| `max_hops` | No | Global setting | Override max hops for this target |
| `retries` | No | Global setting | Override retries for this target |
| `enabled` | No | `true` | Enable/disable this target |
| `tags` | No | - | Custom tags added to all metrics |

## Events & Attributes

This integration reports data via the Infrastructure Agent as **custom events**. Events are stored in New Relic as `InfrastructureEvent` with a `summary` attribute to distinguish between event types:

- **`NetworkPathSample`** - One event per target, per collection interval (path-level summary)
- **`NetworkPathHopSample`** - One event per hop, per target, per collection interval (hop-level detail)

Events are linked via the `traceId` attribute, allowing you to correlate path and hop data from the same trace.

### Querying Events

Events are queried from the `InfrastructureEvent` table using the `summary` attribute:

```sql
-- Query path-level events
FROM InfrastructureEvent SELECT *
WHERE summary = 'NetworkPathSample'
SINCE 1 hour ago

-- Query hop-level events
FROM InfrastructureEvent SELECT *
WHERE summary = 'NetworkPathHopSample'
SINCE 1 hour ago
```

**Note:** The Infrastructure Agent automatically adds additional attributes to all events:
- `entityGuid`, `entityId`, `entityKey`, `entityName` - Entity identification
- `hostname`, `host`, `fullHostname` - Host information
- `agentName`, `agentVersion` - Infrastructure agent details
- `operatingSystem`, `kernelVersion`, `linuxDistribution` - OS metadata
- `category`, `summary` - Event classification (from SDK)

These attributes are available for filtering and faceting in NRQL queries.

### NetworkPathSample Attributes

Path-level event summarizing the entire trace to a target.

#### Core Metrics

| Attribute | Type | Description |
|-----------|------|-------------|
| `traceId` | string | UUID linking this path event to its corresponding hop events. Generated fresh for each trace execution. |
| `reachable` | int | `1` if the final destination responded, `0` otherwise. Set when a probe receives an ICMP Echo Reply or reaches the target IP. |
| `traceCompleted` | int | `1` if the trace received a definitive response (success or explicit rejection), `0` if timed out. Useful to distinguish "host blocking" (`traceCompleted=1, reachable=0`) from "network path broken" (`traceCompleted=0, reachable=0`). |
| `totalHops` | int | Total number of hops discovered in the path (including timeouts). Represents the path length from source to destination. |
| `reachableHops` | int | Number of hops that responded to probes. Excludes hops that returned `*` (timeout). |
| `avgLatencyMs` | float | Average round-trip latency across all responding hops in milliseconds. Calculated as mean of per-hop average latencies. |
| `maxLatencyMs` | float | Maximum average latency observed at any single hop in the path. Useful for identifying bottleneck hops. |
| `minLatencyMs` | float | Minimum average latency observed at any single hop. Typically the first hop (local router). |
| `avgJitterMs` | float | Average jitter across all hops in milliseconds. Jitter is calculated as the absolute difference in latency between consecutive hops. |
| `maxJitterMs` | float | Maximum jitter observed between any two consecutive hops. High values indicate network instability. |
| `minJitterMs` | float | Minimum jitter observed between consecutive hops. |
| `packetLossPercent` | float | Overall packet loss percentage for the entire trace (0-100). Calculated by go-mtr as `(lost probes / total probes) * 100` across all hops. |
| `traceDurationMs` | float | Total wall-clock time to complete the trace in milliseconds. Includes all probe transmissions and response waits. |

#### Target & Source Dimensions

| Attribute | Type | Description |
|-----------|------|-------------|
| `targetHost` | string | The hostname or IP as configured in `targets.yml`. Original user-specified target. |
| `targetName` | string | Display name for the target. Defaults to `targetHost` if not specified in configuration. |
| `targetIp` | string | Resolved IPv4/IPv6 address of the target. Result of DNS resolution on `targetHost`. |
| `sourceIp` | string | IP address of the host running this integration. Determined via outbound connection detection. |
| `sourceHost` | string | Resolved hostname of the source IP (if reverse DNS succeeds). Optional. |
| `protocol` | string | Protocol used for probing: `icmp`, `tcp`, or `udp`. Determines packet type sent. |
| `port` | int | Destination port for TCP/UDP probes. Only present when protocol is `tcp` or `udp`. |
| `pathHash` | string | Comma separated string of hop IPs in order. Changes when the network path changes, useful for detecting route flapping. |
| `error` | string | Error message if the trace failed. Only present on failure (e.g., DNS resolution failure, socket errors). |

#### Destination Geolocation (when `GEOIP_ENABLE=true`)

| Attribute | Type | Description |
|-----------|------|-------------|
| `destinationCountry` | string | Country name of the target IP (e.g., "United States"). From ip-api.com lookup. |
| `destinationCountryCode` | string | ISO 3166-1 alpha-2 country code (e.g., "US"). |
| `destinationCity` | string | City name of the target IP. |
| `destinationIsp` | string | Internet Service Provider name for the target IP. |
| `destinationAsn` | string | Autonomous System Number (e.g., "AS15169"). Identifies the network operator. |
| `destinationAsName` | string | Autonomous System name (e.g., "GOOGLE"). Human-readable AS identifier. |
| `destinationLat` | float | Latitude coordinate of the target IP's approximate location. |
| `destinationLon` | float | Longitude coordinate of the target IP's approximate location. |

#### Custom Tags

| Attribute | Type | Description |
|-----------|------|-------------|
| `tag.<key>` | string | Custom tags from target configuration. Each tag defined in `targets.yml` appears as `tag.<key>`. |

---

### NetworkPathHopSample Attributes

Hop-level event with detailed metrics for each network hop in the path.

#### Core Metrics

| Attribute | Type | Description |
|-----------|------|-------------|
| `traceId` | string | UUID linking this hop event to its parent path event. Use this to JOIN path and hop data in NRQL. |
| `avgLatencyMs` | float | Average round-trip time to this hop in milliseconds. Calculated from multiple probe samples (configured via `RETRIES`). Equivalent to "Avg" in mtr. |
| `minLatencyMs` | float | Minimum (best) latency observed to this hop. Equivalent to "Best" in mtr. Represents optimal network conditions. |
| `maxLatencyMs` | float | Maximum (worst) latency observed to this hop. Equivalent to "Wrst" in mtr. High values may indicate congestion. |
| `lastLatencyMs` | float | Most recent probe's round-trip time. Equivalent to "Last" in mtr. Useful for real-time monitoring. |
| `stddevMs` | float | Standard deviation of latency samples in milliseconds. Equivalent to "StDev" in mtr. High values indicate inconsistent response times. |
| `jitterMs` | float | Latency variation from the previous hop in milliseconds. Calculated as `abs(this_hop_avg - previous_hop_avg)`. Useful for identifying where delays are introduced. |
| `packetLossPercent` | float | Percentage of probes lost at this specific hop (0-100). Calculated as `(1 - probesReceived/probesSent) * 100`. |
| `probesSent` | int | Number of probes transmitted to this hop. Matches the `RETRIES` configuration value. |
| `probesReceived` | int | Number of responses received from this hop. `probesSent - probesReceived` = lost probes. |

#### Hop Identification

| Attribute | Type | Description |
|-----------|------|-------------|
| `hopNumber` | int | Position in the network path (1-indexed). Hop 1 is typically your local router/gateway. |
| `hopIp` | string | IP address of this hop. Shows `*` if the hop did not respond (timeout). |
| `hopHostname` | string | Resolved hostname via reverse DNS lookup. Only present if DNS resolution succeeds. |
| `isDestination` | bool | `true` if this hop is the final destination. Indicates the probe reached the target. |
| `isTimeout` | bool | `true` if all probes to this hop timed out. The hop exists in the path but didn't respond. |
| `hopIsPrivate` | bool | `true` if the hop IP is in a private range (RFC 1918: 10.x, 172.16-31.x, 192.168.x). Private IPs won't have geolocation data. |

#### Path Context Dimensions

| Attribute | Type | Description |
|-----------|------|-------------|
| `targetHost` | string | The target being traced (same as parent NetworkPathSample). Allows filtering hops by target. |
| `targetName` | string | Display name of the target. |
| `targetIp` | string | Resolved target IP address. |
| `sourceIp` | string | Source IP of the tracing host. |
| `protocol` | string | Protocol used: `icmp`, `tcp`, or `udp`. Defaults to `icmp`. |

#### Hop Geolocation (when `GEOIP_ENABLE=true`)

| Attribute | Type | Description |
|-----------|------|-------------|
| `hopCountry` | string | Country name where this hop is located. Not available for private IPs. |
| `hopCountryCode` | string | ISO 3166-1 alpha-2 country code for this hop. |
| `hopRegion` | string | State/province/region name. |
| `hopCity` | string | City name of this hop's location. |
| `hopIsp` | string | ISP operating this hop. Useful for identifying carrier networks. |
| `hopOrganization` | string | Organization owning the IP block. May differ from ISP for enterprise networks. |
| `hopAsn` | string | Autonomous System Number (e.g., "AS7018"). Identifies the network this hop belongs to. |
| `hopAsName` | string | Autonomous System name (e.g., "ATT-INTERNET4"). |
| `hopLat` | float | Latitude coordinate for geographic visualization. |
| `hopLon` | float | Longitude coordinate for geographic visualization. |

#### Custom Tags

| Attribute | Type | Description |
|-----------|------|-------------|
| `tag.<key>` | string | Custom tags inherited from target configuration. Same tags as parent NetworkPathSample. |

## Deployment

### Privilege Requirements

**This integration requires raw socket access to function.** Without elevated privileges, you will see errors like:
```
"error": "trace execution failed: operation not permitted"
```

Raw sockets are needed to:
- Craft custom IP packets with specific TTL values
- Send ICMP Echo, TCP SYN, or UDP probes
- Listen for ICMP Time Exceeded responses from routers

### Linux: Using Capabilities (Recommended)

Instead of running as root, grant only the specific capability needed:

```bash
sudo setcap cap_net_raw=+ep /var/db/newrelic-infra/custom-integrations/nri-net-path
```

This allows the binary to create raw sockets without full root privileges.

### Linux: Running Infrastructure Agent as Root

If the Infrastructure Agent runs as root (default on most installations), the integration will inherit root privileges and work automatically.

### macOS

macOS does not support Linux capabilities. You must either:
- Run the Infrastructure Agent as root, OR
- Run the integration manually with `sudo` for testing:
  ```bash
  sudo TARGETS_FILE=./config/targets.yml ./nri-net-path
  ```

### Docker

Add the `NET_RAW` capability when running the container:

```bash
docker run --cap-add=NET_RAW your-image
```

### Kubernetes

Add the capability to your pod's security context:

```yaml
apiVersion: v1
kind: Pod
spec:
  containers:
    - name: newrelic-infra
      securityContext:
        capabilities:
          add:
            - NET_RAW
```

For the New Relic Infrastructure Agent DaemonSet, add to the agent container:

```yaml
containers:
  - name: newrelic-infrastructure
    securityContext:
      capabilities:
        add:
          - NET_RAW
```

### Privilege Options Summary

| Platform | Method | Notes |
|----------|--------|-------|
| **Linux** | `setcap cap_net_raw=+ep` | **Recommended** - minimal privilege |
| **Linux** | Run agent as root | Works but grants more access than needed |
| **macOS** | Run as root / `sudo` | **Only option** - no capability support |
| **Docker** | `--cap-add=NET_RAW` | Required for containers |
| **Kubernetes** | `securityContext.capabilities.add: [NET_RAW]` | Add to pod spec |

### Protocol Selection Guide

| Target Type | Recommended Protocol | Notes |
|-------------|---------------------|-------|
| Generic network path | ICMP | Most compatible |
| Web servers/APIs | TCP (port 443/80) | Bypasses ICMP filtering |
| DNS servers | UDP (port 53) | Tests actual service path |
| Firewalled networks | TCP | ICMP often blocked |

## Usage

Once configured, the New Relic Infrastructure agent will automatically run the integration periodically and ingest data. To explore the generated events:

1. Open [New Relic One](https://one.newrelic.com/).
2. Navigate to **Query Your Data** or **Metrics & Events**.
3. Query or look for eventTypes: **NetworkPathSample** or **NetworkPathHopSample**.

### NRQL Examples

```sql
-- Network reachability dashboard
SELECT latest(reachable), latest(traceCompleted)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
FACET targetName
SINCE 1 hour ago

-- Latency trends over time
SELECT average(avgLatencyMs)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
AND targetName = 'Google DNS'
TIMESERIES 5 minutes
SINCE 1 hour ago

-- High packet loss alert query
SELECT latest(packetLossPercent), targetHost
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
AND packetLossPercent > 5
FACET targetHost
SINCE 1 hour ago

-- Hop-by-hop latency analysis
SELECT average(avgLatencyMs), latest(hopHostname)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathHopSample'
AND targetName = 'Production API'
FACET hopNumber
ORDER BY hopNumber
SINCE 1 hour ago

-- Correlate path and hop data using traceId
SELECT *
FROM InfrastructureEvent
WHERE summary IN ('NetworkPathSample', 'NetworkPathHopSample')
AND traceId = 'your-trace-id-here'
SINCE 1 hour ago

-- Find problematic hops with high packet loss
SELECT average(packetLossPercent), latest(hopIp), latest(hopHostname)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathHopSample'
AND packetLossPercent > 10
FACET hopNumber, targetName
SINCE 1 hour ago

-- Geographic path visualization
SELECT latest(avgLatencyMs)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathHopSample'
AND hopCountry IS NOT NULL
FACET hopCountry, hopCity
SINCE 1 hour ago

-- Detect path changes
SELECT uniqueCount(pathHash)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
AND targetName = 'Critical Service'
TIMESERIES 1 hour
SINCE 1 day ago

-- Unreachable but trace completed (firewall/blocking detection)
SELECT count(*)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
AND reachable = 0
AND traceCompleted = 1
FACET targetName
SINCE 1 hour ago

-- Jitter analysis per hop
SELECT average(jitterMs), max(jitterMs)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathHopSample'
AND targetName = 'VoIP Server'
FACET hopNumber
ORDER BY hopNumber
SINCE 1 hour ago

-- ASN path analysis (which networks does traffic traverse?)
SELECT latest(avgLatencyMs)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathHopSample'
AND hopAsn IS NOT NULL
FACET hopAsn, hopAsName
SINCE 1 hour ago

-- Identify failing traces with errors
SELECT count(*), latest(error)
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
AND error IS NOT NULL
FACET targetName, error
SINCE 1 hour ago

-- Compare latency across all targets
SELECT average(avgLatencyMs) as 'Avg Latency',
       percentile(avgLatencyMs, 95) as 'P95 Latency'
FROM InfrastructureEvent
WHERE summary = 'NetworkPathSample'
FACET targetName
SINCE 1 hour ago
```

## Troubleshooting

### Common Issues

1. **Permission denied errors**
   - Ensure `cap_net_raw` capability is set
   - Or run as root (not recommended for production)

2. **No metrics reported**
   - Check Infrastructure agent logs: `/var/log/newrelic-infra/newrelic-infra.log`
   - Verify targets.yml is properly formatted
   - Ensure targets are reachable

3. **High packet loss on ICMP**
   - Some networks rate-limit or block ICMP
   - Try TCP protocol instead

4. **GeoIP lookup failures**
   - ip-api.com has rate limits (15 req/min for free tier)
   - The integration handles rate limiting automatically
   - Set `GEOIP_ENABLE=false` to disable if not needed

### Debug Mode

Enable verbose logging by adding to the integration config:

```yaml
integrations:
  - name: nri-net-path
    # ...
    env:
      VERBOSE: "true"
```

## Building

### Prerequisites

- Go 1.25 or higher
- Make

### Steps

1. Clone this repo and open a terminal in the folder where you cloned it.
2. Run `make` to build for all platforms, or:
   - `make macos-arm` for macOS ARM64
   - `make macos-intel` for macOS AMD64
   - `make linux-arm` for Linux ARM64
   - `make linux-intel` for Linux AMD64
   - `make windows` for Windows AMD64

The generated binaries will be located in the `bin/` directory.

## Support

<a href="https://github.com/newrelic?q=nrlabs-viz&amp;type=all&amp;language=&amp;sort="><img src="https://user-images.githubusercontent.com/1786630/214122263-7a5795f6-f4e3-4aa0-b3f5-2f27aff16098.png" height=50 /></a>

This project is actively maintained by the New Relic Labs team. Connect with us directly by [creating issues](../../issues) or [asking questions in the discussions section](../../discussions) of this repo.

We also encourage you to bring your experiences and questions to the [Explorers Hub](https://discuss.newrelic.com) where our community members collaborate on solutions and new ideas.

New Relic has open-sourced this project, which is provided AS-IS WITHOUT WARRANTY OR DEDICATED SUPPORT.

## Security

As noted in our [security policy](https://github.com/newrelic/nr-labs-pages/security/policy), New Relic is committed to the privacy and security of our customers and their data. We believe that providing coordinated disclosure by security researchers and engaging with the security community are important means to achieve our security goals.

If you believe you have found a security vulnerability in this project or any of New Relic's products or websites, we welcome and greatly appreciate you reporting it to New Relic through [HackerOne](https://hackerone.com/newrelic).

## Contributing

Contributions are welcome (and if you submit a Enhancement Request, expect to be invited to contribute it yourself :grin:). Please review our [Contributors Guide](CONTRIBUTING.md).

Keep in mind that when you submit your pull request, you'll need to sign the CLA via the click-through using CLA-Assistant. If you'd like to execute our corporate CLA, or if you have any questions, please drop us an email at opensource@newrelic.com.

## License

This project is distributed under the [Apache 2 license](LICENSE).
