# Deploying hls-hydra

`compose.yml` runs hydra behind Caddy, which terminates TLS. Only Caddy publishes ports (80, 443); hydra and the optional Chrome sidecar are reachable only on the compose network (`172.31.251.0/24`).

## Quick start

```sh
cd deploy
cp .env.example .env && chmod 600 .env
$EDITOR .env                  # at least HYDRA_DOMAIN, HYDRA_ADMIN_PASSWORD, HYDRA_SESSION_KEY, HYDRA_API_TOKENS
mkdir -p downloads config
sudo chown 10001:10001 downloads config   # or your PUID:PGID, see below
docker compose up -d
docker compose ps             # hydra goes healthy, then caddy starts
```

Generate secrets with `openssl rand -base64 48` (session key) and `openssl rand -hex 24` (one API token per device). Then open `https://<HYDRA_DOMAIN>/` and install the userscript from `https://<HYDRA_DOMAIN>/userscript/hydra.user.js` (it comes with the server URL filled in; add an API token in its settings).

Caddy waits for hydra's health check before starting, so a broken config shows up as `hydra` unhealthy in `docker compose ps`; read `docker compose logs hydra`.

## Files

| Path | What |
|---|---|
| `downloads/` (`HYDRA_DOWNLOADS`) | The library, mounted at `/downloads`. Finished files land here, in the folders the rules pick. |
| `hydra-data` volume | Database and in-progress files, mounted at `/data`. |
| `config/` | Mounted at `/config`. `rules.yaml` lives here and decides where downloads land. Without one, hydra uses its built-in rule (`<host>/<yyyy-mm>/<title>.<ext>`); [`rules.example.yaml`](rules.example.yaml) is a commented starting point to copy to `config/rules.yaml`. Edit it in the web UI or by hand; changes are picked up without a restart. An optional `proxies.txt` here feeds the proxy pool. |
| `caddy/Caddyfile` | The proxy. Reload with `docker compose exec caddy caddy reload --config /etc/caddy/Caddyfile`. |

## Using an existing media folder

Point `HYDRA_DOWNLOADS` at it and run hydra as the account that owns it, so files are created with the right owner and Plex/Jellyfin/your shell can read and move them:

```sh
id -u; id -g          # e.g. 1000 and 1000
```

```
HYDRA_DOWNLOADS=/srv/media/videos
PUID=1000
PGID=1000
```

`./config` must be writable by the same ids. The root filesystem of the container is read-only; the only writable places are `/downloads`, `/data`, `/config` and a tmpfs `/tmp`.

The `hydra-data` volume is created owned by uid 10001. If you change `PUID` after the first start, either `chown` the volume's contents to the new ids (`docker run --rm -v hydra_hydra-data:/data alpine chown -R 1000:1000 /data`) or replace the volume with a bind mount in `compose.yml`.

## TLS

- **Public host**: leave `CADDY_TLS` empty. Caddy gets a Let's Encrypt certificate; ports 80 and 443 must reach it and DNS must point at the host.
- **LAN or Tailscale name**: set `CADDY_TLS=tls internal`. Caddy signs with its own CA, which your browser does not trust yet. The userscript talks HTTPS to the server through the browser, so an untrusted certificate makes it fail with "Cannot reach the server". Export the root certificate and import it as a trusted authority:

  ```sh
  docker compose exec caddy cat /data/caddy/pki/authorities/local/root.crt > hydra-root.crt
  ```

  - Firefox: Settings > Privacy & Security > Certificates > View Certificates > Authorities > Import, tick "Trust this CA to identify websites".
  - Windows: double-click the file > Install Certificate > Local Machine > "Trusted Root Certification Authorities".
  - macOS: add to Keychain Access, then set it to "Always Trust". Linux: copy to `/usr/local/share/ca-certificates/` and run `update-ca-certificates` (Chrome and Firefox keep their own stores).

  Opening `https://<host>/` once and clicking through the warning is not enough for the userscript's requests.

### Tailscale

Either point `HYDRA_DOMAIN` at the machine's MagicDNS name or tailnet IP with `CADDY_TLS=tls internal` (as above), or leave Caddy out of the picture: `tailscale serve` can terminate TLS with a real certificate and forward to a published hydra port. In that case remove `caddy` from `compose.yml`, add `ports: ["127.0.0.1:8080:8080"]` to `hydra`, and set `HYDRA_PUBLIC_URL` to the `https://<machine>.<tailnet>.ts.net` address.

## Optional headless Chrome

Some pages only reveal their media once scripts run. The `browser` profile adds a `chrome` service (`chromedp/headless-shell`, 1 GB shared memory, no published ports):

```sh
# in .env
HYDRA_BROWSER_URL=ws://172.31.251.10:9222
```

```sh
docker compose --profile browser up -d
```

`HYDRA_BROWSER_URL` is only meaningful while the profile is running; leave it unset otherwise. The address is the fixed IP compose gives `chrome`, not the name `chrome`: Chrome's DevTools endpoint answers `500 Host header is specified and is not an IP address or localhost` to any other host name. To make the profile the default, set `COMPOSE_PROFILES=browser` in `.env`.

## Proxy pool

The pool is off by default. Nothing is fetched, and no download uses it, until you do both of these:

1. **Give it proxies.** Use any of:
   - a free list in `HYDRA_POOL_SOURCES` (see the commented examples in `.env.example`);
   - a list added on the **Proxies** page;
   - a paste on that page;
   - `config/proxies.txt`, one per line, reloaded when it changes.
2. **Pick a mode.** Add `pool: single` or `pool: spread` to a rule (see [`rules.example.yaml`](rules.example.yaml)), or set `HYDRA_POOL_DEFAULT`.

`single` sends one job through one proxy, resolve included. `spread` splits the download's pieces over `HYDRA_POOL_SPREAD` proxies. The [README](../README.md#proxy-pool) explains the modes, scoring and IP-bound fallback.

- **Health checks.** They fetch `HYDRA_POOL_CHECK_URL` (default `https://www.gstatic.com/generate_204`) through each proxy. hydra therefore needs outbound HTTPS to that host and to the proxies themselves.
- **Lists.** Free lists only contribute public IP addresses. A private address (a LAN proxy) has to go in `proxies.txt` or the paste box.
- **Passwords.** Proxy passwords are kept in the database in the `hydra-data` volume, and never shown in the UI, the API or job logs.
- **Checking it.** The **Proxies** page shows what the pool is doing: tiles, the lists' last fetch, and every proxy's state, latency, score and last error.


## Reverse-proxy notes

- `HYDRA_TRUSTED_PROXIES=172.31.251.0/24` makes hydra believe Caddy's `X-Forwarded-For`. If you change the subnet in `compose.yml`, change it here too (and the chrome address).
- The Caddy access log redacts query strings. `/events` and `/api/v1/events` (server-sent events) are not compressed and are flushed immediately.
- Request bodies are limited to 1 MB; nothing uploads to hydra.
- The application sets its own Content-Security-Policy; Caddy adds only HSTS, `nosniff` and a referrer policy.

## Updating

```sh
docker compose pull && docker compose up -d
```

Pin a release with `HYDRA_TAG=v0.1.0` in `.env`. To build the image from a checkout instead: `make image IMAGE=ghcr.io/battleroid/hls-hydra:local` and set `HYDRA_TAG=local`.
