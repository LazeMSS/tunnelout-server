# tunnelout-server

tunnelOut server, written in Go. It replaces the earlier node.js version and is a drop-in replacement: same
`TO_*` environment variables, same CLI flags, same clients file, same API and dashboard, and the same
`server: tunnelout-server/0.6` header that existing clients check.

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
and the clients file are used as they are. The node.js version is kept on the `legacy-node` branch and the
`v0.6-node` tag.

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

- **Client IP**: tunnels always get the real client IP as the last `X-Forwarded-For` entry and in
  `X-Real-IP`, both for normal requests and WebSocket upgrades.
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
