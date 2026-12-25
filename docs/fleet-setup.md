# Fleet Setup Guide

Hermes Fleet lets multiple Hermes instances discover each other, track online/offline status, and send alerts when a peer goes down. Fleet is **optional** — a single Hermes node works exactly as before with zero fleet configuration.

## Single node vs multi-node

| Setup | What you need |
|-------|----------------|
| **One server** | Nothing. Fleet UI is available but peers list stays empty. |
| **Two or more servers** | Pair each Hermes instance from the dashboard using peer secrets. |

There is no fixed limit on the number of nodes. Each instance only tracks peers you explicitly connect.

## Prerequisites

1. Each Hermes instance must be reachable from the others over HTTP/HTTPS.
2. Set `HERMES_DOMAIN_URL` on **each** node to its public URL (required for handshake callbacks behind NAT or reverse proxy).
3. Optionally set `HERMES_NODE_ID` for a stable node identifier (defaults to `HERMES_SERVER_NAME` or hostname).

## Step-by-step pairing

**On Node A:**

1. Open **Fleet Settings** (`/fleet`).
2. Copy the **Peer secret**.
3. Note the **Public URL** (from `HERMES_DOMAIN_URL`).

**On Node B:**

1. Open the **Dashboard**.
2. Expand **Add peer node**.
3. Enter:
   - **Display name:** e.g. `backup-node`
   - **Peer URL:** Node A's URL (e.g. `https://hermes-a.example.com:4376`)
   - **Remote peer secret:** paste Node A's secret
4. Click **Connect Peer**.

Node B performs a handshake with Node A. Both nodes register each other. Within ~30 seconds, each dashboard should show the peer as **online**.

Node B then [secures the pairing](#securing-a-pairing). **Fleet Settings** shows each peer as **secured** or **legacy**; if it says legacy (an old peer, or Node A cannot reach Node B at its `HERMES_DOMAIN_URL`), fix the cause and click **Secure**.

Repeat for additional nodes (pairwise). For a full mesh of N nodes, connect each pair once from either side.

## Securing a pairing

A node's peer secret is known to every node paired with it, so it cannot prove which of them is calling. A **secured** pairing has its own random key that only the two nodes hold. Heartbeats between them use that key, and [backups between peers](backups.md#receiving-backups-from-peers) require it. New pairings are secured automatically. Pairings made before this feature stay **legacy** (heartbeats keep working) until you secure them.

### Securing existing pairings

1. Upgrade both nodes.
2. **Check the peer URL on both nodes** (**Fleet Settings**, *Address* column). The new key is sent to the stored URL, so whoever answers there can obtain it. To correct a wrong URL on a legacy pairing, [add the peer again](#when-a-peer-moves) on that node.
3. Make sure each node can reach the other at those URLs. The node receiving the request calls the other one back to confirm it.
4. On either node, click **Secure** next to the peer. Once is enough for the pair.
5. If one node already backs up to the other, see [After securing](#after-securing).
6. Optionally, once all of a node's pairings are secured, regenerate its peer secret (**Fleet Settings**) so that copies of the old one stop working. Secured pairings keep working. Read the note below first.

> **Regenerating a peer secret ends the ability to re-secure.** **Secure** and **Re-secure** authenticate with the peer secrets exchanged at pairing. If either node's secret has been regenerated since, they fail with *the node secret was changed since pairing*: remove the peer **on both nodes**, then pair again. A legacy pairing also stops heartbeating as soon as a secret is regenerated.

Removing a peer on a node that receives its backups also removes its repository record, quota and retention there. The data stays on disk, but after pairing again the sender gets a new, **empty** repository ([recovering the old data](backups.md#after-losing-the-sender)). On the sender, edit the Fleet peer destination, choose the new peer, re-enter the repository password, save, then run **Init**.

### Running Secure again

**Re-secure** replaces the pair's key, for example to rotate it or after restoring one node's database (as long as neither peer secret has been regenerated). If it is interrupted, the next heartbeat usually completes it; otherwise click the button again. If both nodes are clicked at once, one may report that securing is already in progress; wait a moment and check the *Pairing* column.

### After securing

Securing or re-securing stops the receiver serving the other node's existing backup repository until the sender fetches new credentials. On whichever node backs up to the other, edit the Fleet peer destination, re-enter the repository password, then save. Until then its backups fail to authenticate. The stored snapshots are kept.

### Old peers and rolling back

- A peer running a version without this feature cannot be secured (*the peer does not support secured pairing; upgrade it*). The pairing stays legacy: heartbeats work, backups between the two do not.
- A secured pairing never falls back to the peer secrets. If you roll one node back to an older version, both nodes show each other as **offline** until you upgrade it again. To stay on the old version, remove the peer on both nodes and pair again.

### When a peer moves

Heartbeats and incoming handshakes do not change a stored URL.

- **Legacy pairing:** on each other node, add the moved peer again (dashboard, **Add peer node**) with its new URL and its current secret. If its secret has also changed, remove the old entry first. Alternatively, remove the peer on both nodes and pair again.
- **Secured pairing:** the record cannot be replaced. Remove the peer on both nodes, then pair again.

## Environment variables

| Variable | Required | Description |
|----------|----------|-------------|
| `HERMES_DOMAIN_URL` | Recommended for fleet | This node's public base URL (e.g. `https://hermes.example.com`) |
| `HERMES_NODE_ID` | No | Stable node ID used in fleet API (fallback: `HERMES_SERVER_NAME`, then hostname) |
| `HERMES_SERVER_NAME` | No | Display name in notifications and default fleet node name |

## API reference

### Public

```
GET /api/health
→ { "status": "ok", "node_id": "my-node" }
```

### Peer authentication (Bearer token)

- **Handshake:** `Authorization: Bearer <target_node_peer_secret>` (from that node's Fleet Settings).
- **Heartbeat:** `Authorization: Bearer <pair_key>` for a secured pairing. A legacy pairing sends `<this_node_peer_secret>` (your secret the remote stored at pairing). The receiver matches the token to a registered peer.
- **Securing:** `POST /api/fleet/pairkey` and `/api/fleet/pairkey/confirm` take `Authorization: Bearer <target_node_peer_secret>`. They are used between nodes only; the pair key is never shown in the UI or returned by the admin API.

```
POST /api/fleet/handshake
Authorization: Bearer <target_node_peer_secret>
{
  "node_id": "node-a",
  "name": "Node A",
  "address": "https://hermes-a.example.com",
  "peer_secret": "<node-a-secret-for-callback>"
}
→ { "node_id": "node-b", "name": "Node B", "address": "https://hermes-b.example.com" }

POST /api/fleet/heartbeat
Authorization: Bearer <pair_key, or this_node_peer_secret if legacy>
{
  "node_id": "node-a",
  "name": "Node A",
  "address": "https://hermes-a.example.com"
}
→ 204 No Content
```

### Admin (session or Basic Auth)

```
GET  /api/fleet/peers
GET  /api/fleet/local
POST /api/fleet/peers        { "name", "address", "peer_secret" }
PUT  /api/fleet/local        { "name", "regenerate_secret": true }
DELETE /api/fleet/peers/{id}
```

## Docker: two-node local test

```yaml
services:
  hermes-a:
    image: ghcr.io/infydex/hermes:latest
    ports: ["4376:4376"]
    environment:
      - HERMES_SESSION_SECRET=change-me-to-a-random-64-char-hex-string-at-least-32-bytes
      - HERMES_NODE_ID=node-a
      - HERMES_DOMAIN_URL=http://localhost:4376
    volumes:
      - ./data-a:/data

  hermes-b:
    image: ghcr.io/infydex/hermes:latest
    ports: ["4377:4376"]
    environment:
      - HERMES_SESSION_SECRET=change-me-to-a-random-64-char-hex-string-at-least-32-bytes
      - HERMES_NODE_ID=node-b
      - HERMES_DOMAIN_URL=http://localhost:4377
    volumes:
      - ./data-b:/data
```

1. Start both containers.
2. Open `http://localhost:4376/fleet` → copy peer secret.
3. Open `http://localhost:4377` → add peer with URL `http://host.docker.internal:4376` (or host IP) and Node A's secret.

## Troubleshooting

| Problem | Fix |
|---------|-----|
| Handshake failed | Check URL, firewall, and that the remote peer secret is correct |
| Peer stays offline | Verify `HERMES_DOMAIN_URL` on both nodes; check heartbeat can reach `/api/fleet/heartbeat` |
| Cannot add peer | Set `HERMES_DOMAIN_URL` on the node doing the add |
| Secret leaked | Regenerate in Fleet Settings. Secured pairings keep working; re-pair legacy ones (remove the peer on both nodes first). See [Securing a pairing](#securing-a-pairing) |
| Handshake returns 409 | The other node already has a peer that conflicts on node ID, URL or secret (regenerated secret, reinstall, changed URL), or the pairing is secured. Remove that peer there (on both nodes if secured), then add it again |
| Peer moved to a new URL | See [When a peer moves](#when-a-peer-moves) |
| Secure fails: *not confirmed at the stored peer URL* | Check the peer URL on both nodes and that each can reach the other |

## Security notes

- A handshake cannot replace a secured peer. It cannot replace a legacy peer (same node ID or URL) unless it presents the secret that peer is registered with, and an incoming one cannot change its node ID or URL. To accept a new secret, remove the peer first.
- Peer secrets and pair keys are stored in the local SQLite database (plaintext in Phase 1).
- **Residual risk:** anyone holding node B's peer secret (every node paired with B does) can register on B under the node ID of a node that B has **not yet** paired with, and secure that record. The impostor cannot read the real node's data (it only gets a new, empty backup repository), but the real node is then refused when it tries to pair. Fix: B's administrator removes the bogus peer, then pairs again. Regenerate B's peer secret if you no longer trust a node that has it (see the note under [Securing existing pairings](#securing-existing-pairings)).
- Use HTTPS for internet-facing nodes.
- Peer API auth is separate from admin login credentials.
- Do not expose Hermes to the public internet without changing default credentials.

## Future: folder sync

Fleet does not sync folders or run remote commands. To back up to a peer, see [Receiving backups from peers](backups.md#receiving-backups-from-peers). To mirror a folder, you can use a **shell job** with `rsync -e ssh` on the scheduling node; the fleet panel shows whether the peer host is reachable.
