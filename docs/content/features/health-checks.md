---
title: "Health checks"
description: "Let a proxy or an uptime monitor check an app without waking it up or seeing it as down while it sleeps."
icon: heart
weight: 185
---

A health check that targets your app directly does not work well with Sablier: it either keeps the app awake, or fails as soon as Sablier stops it. Point it at Sablier instead:

```bash
curl -i 'http://sablier:10000/api/instances/health?names=whoami'
curl -i 'http://sablier:10000/api/instances/health?group=demo'
```

```json
{"status":"healthy","instances":[{"name":"whoami","state":"idle"}]}
```

The endpoint never starts an instance and never extends a session. Repeat `names` to check several instances at once. An [optional instance](/features/optional-instances/) (`optional:` prefix) is listed but does not affect the status.

## States

| State | HTTP status | Meaning |
|-------|-------------|---------|
| `ready` | `200` | The instance is running and ready. |
| `idle` | `200` | The instance is not running, and the next request starts it. This includes an instance paused by [anti-affinity](/features/anti-affinity/). |
| `starting` | `200` | The instance is starting. |
| `failing` | `503` | The last start failed, the instance went down or stopped being ready during its session, it is still not ready after 5 minutes, or it cannot be inspected. |

With several instances, one `failing` instance is enough to get a `503`. An unknown group returns `404`.

`ready` relies on what the provider reports, so define a healthcheck on your containers: without one, a running container is always `ready`.

### A failure does not last after the app goes down

A proxy that stops routing to an unhealthy target also stops sending the request that would start the app again. When an instance crashes during its session, Sablier therefore reports it as `failing` for the [default session duration](/reference/cli/), up to 5 minutes, then as `idle`, so the next visitor starts it again. A failed start is also reported for up to 5 minutes.

Crashes are remembered in memory only: after a Sablier restart, an instance that crashed earlier is `idle`.

## Configure the health check

Send a `GET` request to the endpoint and expect a `200`. Whatever runs the check must be able to reach Sablier, for example through a shared Docker network. Only the health check goes to Sablier directly: the traffic must still go through the reverse proxy that runs the Sablier plugin.

If Sablier is down, the check fails even if the app is running.
