# tunnelout-server

tunnelOut exposes web servers running on clients' machines to the internet through subdomains of your own
server, with per-client keys, reserved hostnames, basic auth and a dashboard.

This is the tunnelOut server, written in Go. It speaks the localtunnel client protocol and sends the
`server: tunnelout-server/0.6` header that tunnelOut clients check.

## Build

```sh
go build -o tunnelout-server .
# cross compile for the server
GOOS=linux GOARCH=amd64 go build -o tunnelout-server .
```

The result is a single static binary with no runtime dependencies. Built inside a git checkout, it knows
its commit: `--version`, the startup log and the dashboard show it, for example `1.0.0 (a0208bf)`.

## Running it as a service

This sets the server up on a Linux server with systemd, built from a git checkout in
`/opt/tunnelout-server`. The code is owned by your own login user, and the service runs as a separate
user `tunnelout` without root: systemd gives it the right to use ports 80 and 443, and it reads the TLS key
through the `ssl-cert` group. The commands assume Ubuntu and a wildcard Let's Encrypt certificate made with
certbot; replace `example.com` with your domain.

**1. Install Go and get the code**

```sh
sudo snap install go --classic
sudo install -d -o "$USER" -g "$USER" -m 755 /opt/tunnelout-server
git clone https://github.com/LazeMSS/tunnelout-server.git /opt/tunnelout-server
cd /opt/tunnelout-server
go build -o tunnelout-server .
```

**2. Create the service user**

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin tunnelout
```

**3. Configure**

`.env` lists every option, commented out. Put your settings in `.env.local` and the clients in
`.clients.local.json` (see [Configuration](#configuration)). Git ignores both, so `git pull` never touches
them:

```sh
cp .env .env.local
nano .env.local        # TO_DOMAIN, TO_KEY_FILE, TO_CERT_FILE, TO_DASHBOARD_USER/PASS, ...
                       # and TO_CLIENTS_FILE=.clients.local.json
cp clients.json .clients.local.json
nano .clients.local.json
```

Relative paths in `.env.local` are relative to `/opt/tunnelout-server`. The config and the clients file
hold secrets, so only the service user may read them. The dashboard writes the clients file (and a
`.bak` copy of it), and the server writes `lastseen.json`. The service user can not create files in the
folder, so create those files once for it:

```sh
for f in .env.local .clients.local.json .clients.local.json.bak lastseen.json; do
  sudo touch "$f" && sudo chown tunnelout:tunnelout "$f" && sudo chmod 600 "$f"
done
```

After this, edit them with `sudo nano`.

**4. Give the service user the TLS key**

A wildcard certificate (`*.example.com`) needs a DNS challenge, for example with a certbot DNS plugin.
Certbot makes the key readable by root only, so give the `ssl-cert` group read access, and do it again
after every renewal with a deploy hook:

```sh
sudo tee /etc/letsencrypt/renewal-hooks/deploy/tunnelout-key-perms.sh > /dev/null <<'EOF'
#!/bin/sh
# Let the ssl-cert group (tunnelout) read the certificate key.
chgrp ssl-cert /etc/letsencrypt/live /etc/letsencrypt/archive /etc/letsencrypt/archive/*/privkey*.pem
chmod 750 /etc/letsencrypt/live /etc/letsencrypt/archive
chmod 640 /etc/letsencrypt/archive/*/privkey*.pem
EOF
sudo chmod 755 /etc/letsencrypt/renewal-hooks/deploy/tunnelout-key-perms.sh
sudo /etc/letsencrypt/renewal-hooks/deploy/tunnelout-key-perms.sh
sudo -u tunnelout -g ssl-cert head -c 27 /etc/letsencrypt/live/example.com/privkey.pem; echo
```

The last line must print `-----BEGIN PRIVATE KEY-----`. The server reloads the certificate by itself
when it changes, so a renewal needs no restart.

**5. Install the service**

`tunneloutserver.service` runs `startserver.sh`, which checks that the key, certificate and clients file
can be read before it starts the server.

```sh
sudo cp tunneloutserver.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now tunneloutserver
journalctl -u tunneloutserver -f
```

The log should say `listening on 0.0.0.0:443 (https)`.

**6. Open the firewall**

Besides 80 and 443, clients connect to the tunnel ports, which the kernel picks from its local port range
(`cat /proc/sys/net/ipv4/ip_local_port_range`, usually 32768-60999). With ufw:

```sh
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw allow 32768:60999/tcp
```

**Updating**

```sh
cd /opt/tunnelout-server && git pull && go build -o tunnelout-server . && sudo systemctl restart tunneloutserver
```

Connected clients drop for a few seconds and connect again by themselves. The dashboard shows the commit
the server was built from; `-dirty` after it means the checkout has changes or files git does not know.

## Dashboard

The dashboard is at `https://example.com/dashboard/` (log in with `TO_DASHBOARD_USER` /
`TO_DASHBOARD_PASS`). It shows the tunnels with their traffic, the clients from the clients file
(including when an offline client was last online), the server's state, and lets you add, edit and
remove clients.

The `dashboard/` folder is embedded in the binary. If a `dashboard/` folder exists in the working directory
(or next to the binary), files in it are used instead, file by file. Files missing from the local folder
are served from the embedded copy. So you can customize, for example, only `main.css` without rebuilding.
The startup log says which one is used.

## Configuration

`.env` / `.env.local` in the working directory, `TO_*` environment variables, or CLI flags
(`./tunnelout-server -h`). Real environment variables win over `.env.local`, which wins over `.env`.
`--debug` (or `DEBUG=tunnelout*`) turns on verbose logging.

The clients file maps each client key to the hostname it gets, optionally with more fields that the
dashboard shows and edits:

```json
{
  "secret-key-1": "myhouse",
  "secret-key-2": { "hostname": "garage", "owner": "Jane" }
}
```

Hostnames are 4-63 letters, digits and dashes, and are used in lower case. A plain list of keys
(`["host1", "host2"]`) also works; then the key is the hostname as well.

**Last seen** (`TO_LASTSEEN` / `--last-seen`, on by default): the server remembers when each client of the
clients file was last online, so the dashboard can show for how long a client has been offline. The times
are kept in `lastseen.json` next to the clients file (`TO_LASTSEENFILE` / `--last-seen-file` to put it
elsewhere), written at most once a minute. `--last-seen=false` turns it off.

## Security and behaviour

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
- **Failed logins are limited**: after 5 wrong admin, tunnel or tunnel dashboard logins, client keys or API
  keys, the IP gets `429` for 5 minutes.
- **The request log hides secrets**: `Cookie`, `Authorization` and key headers show as `[redacted]` in the
  tunnel dashboard and `/api/tunnels`, because the tunnel login is shared with its visitors.
- **The dashboard runs only its own code**: no third-party scripts, a Content-Security-Policy, and
  everything from visitors (request headers, whois answers) is shown as text.
- **Client IP**: tunnels always get the real client IP as the last `X-Forwarded-For` entry and in
  `X-Real-IP`, both for normal requests and WebSocket upgrades. They also get `X-Forwarded-Proto`
  (`https` or `http`) and `X-Forwarded-Host`; values for these sent by the visitor are dropped.
- **Tunnel basic auth also covers WebSocket upgrades.**
- **TLS certificates are reloaded automatically** when the files change (checked at most once a minute), so
  a Let's Encrypt renewal needs no restart.
- **Streaming responses** (SSE, long polling) are passed through without buffering.
- **HTTP/2** is offered to browsers on the main HTTPS port.
- A failing tunnel request returns `502` instead of hanging.
- The clients file keeps its key order when the dashboard saves it. Fields inside an entry are written in
  alphabetical order.

## Tests

```sh
go test ./...
```

## Background

tunnelOut started in 2020 as a fork of [localtunnel's server](https://github.com/localtunnel/server) by
Roman Shtylman, by way of other forks of it. Over the years it grew client keys and reserved hostnames,
basic auth, a dashboard, an API and login blocking, until little of the original was left. The earlier
node.js version is archived at [LazeMSS/tunnelout-server-node](https://github.com/LazeMSS/tunnelout-server-node).

This repository is a rewrite in Go with its own history. It keeps the localtunnel client protocol, and the
design of the tunnel socket pool comes from localtunnel. Because of that, the original MIT license and
copyright notice are kept in [LICENSE](LICENSE).
