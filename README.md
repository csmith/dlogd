# dlogd

> [!CAUTION]
> This code was written entirely by LLMs and hasn't been reviewed by a
> human. I think it's worth releasing because it does something useful,
> and I use it regularly myself. It works for how I use it, but I offer
> no guarantees beyond that.

dlogd serves Docker container logs as plain text over HTTP, so they can be read
with `curl` or by tools that don't want to deal with streaming JSON. It can also
count log lines matching configured patterns, and expose the counts as
Prometheus metrics.

The web UI needs a login and the API needs an access token, both from an OpenID
Connect provider such as Pocket ID. Metrics are served without either, on a
separate port.

## Running it

dlogd is published as the `ghcr.io/csmith/dlogd` image.
[examples/docker-compose](examples/docker-compose) has a complete setup to copy:
dlogd reaching Docker through [dsp](https://github.com/greboid/dsp), a read-only
socket proxy, with metrics scraped by Prometheus over the compose network.

dlogd serves plain HTTP and doesn't check the `Host` header, so it's meant to
run behind a TLS-terminating reverse proxy that serves `URL` and forwards to
dlogd's port 8080. Keep that port off anything browsers can reach directly: the
example publishes it only on localhost, for a proxy on the host.

dlogd doesn't restrict who can use it: anyone who can sign in to its client at
the issuer, or holds a valid token for its `URL`, can read every container's
logs. Limit the client to the people who should have that access (in Pocket ID,
by restricting it to certain users or groups).

## Configuration

dlogd connects to Docker using the standard Docker environment variables
(`DOCKER_HOST`, etc.). Pointing `DOCKER_HOST` at a read-only socket proxy is
recommended over mounting the Docker socket directly.

| Env var           | Flag               | Default | Description                                |
|-------------------|--------------------|---------|--------------------------------------------|
| `ADDRESS`         | `-address`         | `:8080` | Address to serve the web UI and API on     |
| `METRICS_ADDRESS` | `-metrics-address` | `:9090` | Address to serve Prometheus metrics on     |
| `PATTERNS`        | `-patterns`        |         | File or directory of log patterns to count |
| `LOG_LEVEL`       | `-log.level`       | `info`  | Lowest level of logs to output             |
| `LOG_FORMAT`      | `-log.format`      | `text`  | Log format: `text` or `json`               |

### Authentication

| Env var              | Flag                  | Default               | Description                                                      |
|----------------------|-----------------------|-----------------------|------------------------------------------------------------------|
| `URL`                | `-url`                |                       | dlogd's public URL, such as `https://dlogd.example.com`          |
| `OIDC_ISSUER`        | `-oidc-issuer`        | `https://id.929w.net` | OpenID Connect issuer that logins and API tokens come from       |
| `OIDC_CLIENT_ID`     | `-oidc-client-id`     |                       | Client ID for web logins                                         |
| `OIDC_CLIENT_SECRET` | `-oidc-client-secret` |                       | Client secret for web logins                                     |
| `OIDC_SESSION_KEY`   | `-oidc-session-key`   |                       | At least 32 characters; signs session cookies                    |
| `NO_LOGIN`           | `-no-login`           | `false`               | Serve everything without a login or token, e.g. for local runs   |

All but `OIDC_ISSUER` are required unless `NO_LOGIN` is set. Register
`<URL>/auth/callback` as the client's callback URL. Changing the session key logs
everyone out; otherwise a login lasts until 05:00 UK time.

## Metrics

`/metrics` on `METRICS_ADDRESS` exposes Prometheus metrics, including a count of
the log lines matching each pattern in each container. It has no authentication,
so keep that port reachable only by the scraper, such as on an internal container
network:

```
dlogd_log_matches_total{pattern="errors",container="web-1"} 3
```

Patterns are configured in a YAML file. `PATTERNS` can instead point to a
directory, in which case every `.yml` and `.yaml` file directly inside it is
loaded. Pattern names must be unique across all files, and changes are picked up
when dlogd restarts.

```yaml
patterns:
  - name: errors
    regex: '(?i)\berror\b'
  - name: slow-queries
    regex: 'slow query'
    container: '^web-'
    image: '^postgres:'
```

`regex` is matched against each line, without its timestamp. The optional
`container` and `image` regexes limit a pattern to matching containers. When both
are given, a container must match both.

Counters start from zero when dlogd starts, without counting older logs. Every
pattern is exported at zero as soon as a container it applies to is seen, and
removed when no container of that name exists.

`dlogd_follow_errors_total{container="web-1"}` counts failed attempts to follow a
container's logs, such as when its logging driver can't be read. Containers being
removed don't count as failures.

`dlogd_follow_disconnected_since_seconds{container="web-1"}` is the Unix time
when dlogd lost a running container's logs, or zero while it's connected. Matches
aren't counted while disconnected, so it's worth alerting on alongside any alert
on the matches. A short interruption, such as a socket proxy restarting, can
cause several failed attempts but doesn't lose lines Docker still has, so alert
on how long it's lasted:

```
time() - (dlogd_follow_disconnected_since_seconds > 0) > 300
```

## Web UI

`/` lists containers, and `/c/{id-or-name}` shows a container's logs. The logs
page takes the same `tail` and `since` parameters as the API, and can follow
new lines as they arrive.

## API

Requests need an access token from the issuer, with dlogd's `URL` in its
audience, sent as `Authorization: Bearer <token>`. With Pocket ID, a client gets
one with the client credentials grant, passing `resource=<URL>`. Any valid token
gives full access.

### `GET /api/containers`

Lists all containers, including stopped ones, as JSON:

```json
[{"id": "1500a0d8…", "name": "web-1", "image": "nginx:latest", "state": "running"}]
```

Optional query parameters `name` and `image` filter by case-insensitive
substring. When both are given, a container must match both.

### `GET /api/containers/{id-or-name}/logs`

Returns a container's logs as plain text, one line per log entry, prefixed with
an RFC3339 timestamp. stdout and stderr are interleaved.

| Parameter | Default | Description                                                      |
|-----------|---------|------------------------------------------------------------------|
| `tail`    | `500`   | Number of the newest matching lines to return, or `all`          |
| `since`   |         | Only lines after this time: RFC3339, or a duration such as `15m` |
| `until`   |         | Only lines before this time: RFC3339, or a duration              |
| `follow`  | `false` | Keep streaming new lines until the container stops               |

`tail` applies to the lines between `since` and `until`. If older lines in that
range were left out, the response has an `X-Logs-Truncated: true` header. Unless
following or using `tail=all`, at most the newest 16 MiB is returned.
