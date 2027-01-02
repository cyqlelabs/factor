# Run the meeting point yourself

Factors and the agents you connect to them meet at a rendezvous: one small server
that brings the two ends together and passes on bytes it cannot read. This guide
takes you from nothing to your own, at an address of yours, together with the page
that Claude, ChatGPT or Gemini open on a phone. Nothing then goes through
`fctr.app`.

## What you need

| | |
|---|---|
| A Linux server | One core and 512 MB are plenty. Your people's Factors stay where they are |
| A name for it | A DNS record such as `factor.example.com`, used for nothing else: the page keeps its keys under that name |
| Port 443 (TCP) open | Everything uses it. Port 80 too, if Caddy is to get the certificate |
| Port 3478 (UDP) open | Optional. It lets two ends on different networks find a direct path. Without it they stay on the relay |

## The server

1. **Install Factor and the page.** Both come from the same release.

   ```bash
   cd "$(mktemp -d)"
   for f in factor-linux-amd64 factor-page.tar.gz SHA256SUMS; do
     curl -fLO "https://github.com/cyqlelabs/factor/releases/latest/download/$f"
   done
   sha256sum --ignore-missing -c SHA256SUMS
   sudo install -m 0755 factor-linux-amd64 /usr/local/bin/factor
   sudo mkdir -p /srv/factor-page
   sudo tar xzf factor-page.tar.gz -C /srv/factor-page
   ```

2. **Give it a user, and create its store.** Start it once with `--init`, and stop it
   with Ctrl+C when it says it is serving.

   ```bash
   sudo useradd --system --create-home --home-dir /var/lib/factor-rendezvous \
     --shell /usr/sbin/nologin factor-rendezvous
   sudo -u factor-rendezvous factor rendezvous --init --data /var/lib/factor-rendezvous/store
   ```

   Use `--init` this once only. Without it, a rendezvous that finds its store gone
   refuses changes, so an agent you removed cannot come back after a disk failure.

3. **Run it as a service.** Save this as
   `/etc/systemd/system/factor-rendezvous.service`:

   ```ini
   [Unit]
   Description=Factor rendezvous
   Wants=network-online.target
   After=network-online.target

   [Service]
   User=factor-rendezvous
   ExecStart=/usr/local/bin/factor rendezvous --data /var/lib/factor-rendezvous/store \
     --page-dir /srv/factor-page --trust-proxy --stun :3478
   Restart=always
   NoNewPrivileges=yes
   ProtectSystem=strict
   ReadWritePaths=/var/lib/factor-rendezvous
   ProtectHome=yes
   PrivateTmp=yes

   [Install]
   WantedBy=multi-user.target
   ```

   ```bash
   sudo systemctl enable --now factor-rendezvous
   ```

   Leave `--stun :3478` out if you keep that port closed. If agents reach the relay
   through a service that carries no UDP, such as Cloudflare, add
   `--stun-host stun.example.com`, a name that leads straight to this server. The last
   entry of `X-Forwarded-For` then still has to be the caller's address and not the
   service's: everybody behind one address counts as being on one network, and a Factor
   tells an agent on its own network its local addresses. With Cloudflare, use a tunnel
   straight to `127.0.0.1:8740` and leave out step 4.

4. **Put HTTPS in front.** With [Caddy](https://caddyserver.com/docs/install), this is
   the whole of `/etc/caddy/Caddyfile`, and it gets the certificate by itself:

   ```
   factor.example.com {
   	reverse_proxy 127.0.0.1:8740
   }
   ```

   Another proxy works if it passes WebSockets and the `Host` header on, adds the
   caller's address as the last entry of `X-Forwarded-For`, and leaves the page's
   headers and compressed files as they are. nginx replaces `Host` unless it is told
   `proxy_set_header Host $host;`, and the page then cannot connect. Each connection carries a ping every 15 seconds, so an idle limit
   above that is enough.

5. **Check it.**

   ```bash
   curl https://factor.example.com/healthz    # {"ok":true,…}
   curl -sI https://factor.example.com/ | grep -i content-security-policy
   ```

   Open the address in a browser too. It says "Connect an app to your Factor".

## Each Factor

Add both addresses to `~/.factor/config.json`. A running gateway notices within
seconds, and asks you in your last chat before it uses the page, since whoever serves
that could read what goes through it.

```json
{
  "swarm": { "rendezvous": "wss://factor.example.com" },
  "connections": { "page": "https://factor.example.com" }
}
```

Now tell Factor "let an agent connect". The note it gives you holds your addresses,
both for an app on a phone and for an agent with a terminal, so nobody has to
configure anything on their side.

What was connected before stays where it was. A swarm keeps the rendezvous it was
founded on, and outside agents move once the last of the old ones is disconnected.

## Keep the record

Each Factor writes down who was let in, what each agent could do, and every request
with its tools, cost and outcome. It never writes what was asked or answered. There
are two ways to collect it:

- **Ship the files.** Point your log collector at `~/.factor/activity/*.jsonl`. There
  is one file a day, with one JSON object per line.
- **Ask for it.** `factor activity --since 24h --json` prints the same lines.

```json
{"at":"2027-01-04T09:12:31Z","via":"connections","event":"request","agent":"k5tq…","name":"Claude","access":"may ask","task":"019b…","tools":["web_search"],"usd":0.004,"seconds":6.2,"outcome":"answered","replaced":1}
```

`replaced` counts the private details taken out of the answer. Files older than
`connections.log_days` (90) are deleted, and a file's owner can change it, so ship the
record somewhere else if you have to prove what happened.

The limits you can set on each machine are in
[What a connected agent can do](connect.md#what-a-connected-agent-can-do).

## Keep it running

| | |
|---|---|
| Update | Repeat step 1, then `sudo systemctl restart factor-rendezvous`. Agents reconnect by themselves |
| Back up | `/var/lib/factor-rendezvous/store`, the only thing it keeps. It lists which keys belong together, and no content |
| Restore | Put the store back before you start the service |
| Make room | One agent may relay 32 KB a second and 15 MB a day; `--rate` and `--daily` raise both, in bytes. `--per-ip` raises the 30 connections a minute allowed from one address, which a large office shares |

**Anyone who knows the address can use the rendezvous** to pair Factors of their own,
within those limits. That gives them no way into yours. To keep strangers off it,
allow port 443 only from your network or VPN, which phones then need as well.

**Check that the page is the published one.** Whoever serves it supplies the code that
runs in your people's browsers. From a checkout of the release you installed, this
compares every file byte for byte:

```bash
FACTOR_LIVE_PAGE=https://factor.example.com go test -count=1 -run 'TestTheLivePage$' -v ./internal/connections/page
```
