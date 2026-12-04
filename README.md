# tunnelout-server

tunnelOut exposes web servers running on clients' machines to the internet through subdomains of your own
server, with per-client keys, reserved hostnames, basic auth and a dashboard.

This is the tunnelOut server, written in Go. It replaces the earlier node.js version and is a drop-in
replacement: same `TO_*` environment variables, same CLI flags, same clients file, same API and dashboard,
and the same `server: tunnelout-server/0.6` header that existing clients check.

## Build

```sh
go build -o tunnelout-server .
# cross compile for the server
GOOS=linux GOARCH=amd64 go build -o tunnelout-server .
```

The result is a single static binary with no runtime dependencies.

## Running it as a service

Put the `tunnelout-server` binary in the repository folder (next to `startserver.sh`). Configure it with
`.env`, which has every option commented out with an example. `startserver.sh` checks that the cert and
clients files can be read and then starts the binary. `tunneloutserver.service` is a systemd unit that runs
`startserver.sh`. Adjust the path and user in it.

Upgrading from the node.js version: build the binary, put it in place, and restart the service. The `.env`
and the clients file are used as they are.

If the server runs from a git clone of the old node.js repository, its `origin` now points to this
repository, whose history is unrelated to the old one. Make a fresh clone of this repository instead of
running `git pull` in the old clone.

## Dashboard

The `dashboard/` folder is embedded in the binary. If a `dashboard/` folder exists in the working directory
(or next to the binary), files in it are used instead, file by file. Files missing from the local folder
are served from the embedded copy. So you can customize, for example, only `main.css` without rebuilding.
The startup log says which one is used.

## Configuration

Like the node server: `.env` / `.env.local` in the working directory, `TO_*` environment variables, or CLI
flags (`./tunnelout-server -h`). Real environment variables win over `.env.local`, which wins over `.env`.
`--debug` (or `DEBUG=tunnelout*`) turns on verbose logging.

## Differences from the node server

- **Tunnel socket IP check** (`TO_TUNNEL_IP_CHECK` / `--tunnel-ip-check`): the tunnel ports are open to
  everyone, and the localtunnel protocol has no socket authentication, so anyone who finds a tunnel's port
  could join its socket pool and receive its requests. Sockets from another IP than the one that opened the
  tunnel are logged (`log`, the default: "socket from unexpected IP"), rejected (`true`) or ignored
  (`false`). Run with `log` first and check the log before you switch to `true`.
  Sockets from the same network as the tunnel's address count as the client's own: some ISPs' NAT sends
  connections out from several addresses (a whole /16 has been seen). The network size is
  `TO_TUNNEL_IP_PREFIX4` / `--tunnel-ip-prefix4` (default 16) and `TO_TUNNEL_IP_PREFIX6` /
  `--tunnel-ip-prefix6` (default 48); 32 and 128 mean the address itself.
- **Freed tunnel ports are not reused at once**: a tunnel's port stays out of use for 5 minutes after the
  tunnel is removed, so a client that still dials its old port cannot join another client's tunnel. This
  only covers ports freed while the server runs, not across a restart.
- **Failed logins are limited**: after 5 wrong admin, tunnel or tunnel dashboard logins or API keys, the IP
  gets `429` for 5 minutes. Node only limited wrong client keys.
- **The request log hides secrets**: `Cookie`, `Authorization` and key headers show as `[redacted]` in the
  tunnel dashboard and `/api/tunnels`, because the tunnel login is shared with its visitors.
- **Client IP**: tunnels always get the real client IP as the last `X-Forwarded-For` entry and in
  `X-Real-IP`, both for normal requests and WebSocket upgrades. They also get `X-Forwarded-Proto`
  (`https` or `http`) and `X-Forwarded-Host`; values for these sent by the visitor are dropped.
- **Tunnel basic auth also covers WebSocket upgrades**. Node let upgrades through without auth.
- **TLS certificates are reloaded automatically** when the files change (checked at most once a minute), so
  a Let's Encrypt renewal needs no restart.
- **Streaming responses** (SSE, long polling) are passed through without buffering.
- **HTTP/2** is offered to browsers on the main HTTPS port.
- A failing tunnel request returns `502` instead of hanging.
- The clients file keeps its key order when the dashboard saves it. Fields inside an entry are written in
  alphabetical order.
- The array form of the clients file (`["host1", "host2"]`) works. In node, lookups in it crashed.
- `/api/status` reports Go runtime numbers in `enviroment` instead of node's process numbers.

## Tests

```sh
go test ./...
```

## Background

tunnelOut started in 2020 as a fork of [localtunnel's server](https://github.com/localtunnel/server) by
Roman Shtylman, by way of other forks of it. Over the years it grew client keys and reserved hostnames,
basic auth, a dashboard, an API and login blocking, until little of the original was left. That node.js
version is archived at [LazeMSS/tunnelout-server-node](https://github.com/LazeMSS/tunnelout-server-node).

This repository is a rewrite in Go with its own history. It keeps the localtunnel client protocol, and the
design of the tunnel socket pool comes from localtunnel. Because of that, the original MIT license and
copyright notice are kept in [LICENSE](LICENSE).
