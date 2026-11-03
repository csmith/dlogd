# dlogd

dlogd serves Docker container logs as plain text over HTTP, so they can be read
with `curl` or by tools that don't want to deal with streaming JSON.

It has no authentication, so it should only be exposed on a trusted network.

## Configuration

dlogd connects to Docker using the standard Docker environment variables
(`DOCKER_HOST`, etc.). Pointing `DOCKER_HOST` at a read-only socket proxy is
recommended over mounting the Docker socket directly.

| Env var      | Flag          | Default | Description                    |
|--------------|---------------|---------|--------------------------------|
| `ADDRESS`    | `-address`    | `:8080` | Address to listen on           |
| `LOG_LEVEL`  | `-log.level`  | `info`  | Lowest level of logs to output |
| `LOG_FORMAT` | `-log.format` | `text`  | Log format: `text` or `json`   |

## Web UI

`/` lists containers, and `/c/{id-or-name}` shows a container's logs. The logs
page takes the same `tail` and `since` parameters as the API, and can follow
new lines as they arrive.

## API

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
| `tail`    | `500`   | Number of lines from the end to return, or `all`                 |
| `since`   |         | Only lines after this time: RFC3339, or a duration such as `15m` |
| `until`   |         | Only lines before this time: RFC3339, or a duration              |
| `follow`  | `false` | Keep streaming new lines until the container stops               |

```sh
curl 'http://dlogd:8080/api/containers/web-1/logs?since=1h&tail=all'
```
