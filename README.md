# gobds

A proxy in front of Minecraft Bedrock Dedicated Server. Players connect to
gobds. gobds connects to BDS. Packets that should never reach the server are
dropped here, before the Script API has to notice them.

Built on [gophertunnel](https://github.com/Sandertv/gophertunnel). One process
can front several worlds. Built for PokeBedrock, and the config is just a list
of listen addresses and backends.

```mermaid
flowchart LR
  client[Bedrock client]
  client -->|RakNet| proxy[gobds]
  client -->|NetherNet| proxy
  proxy -->|RakNet| bds[BDS]
  bds -->|world and script chat| proxy
  proxy -->|rewritten packets| client
```

The public port is gobds. BDS stays on loopback, or wherever `RemoteAddress`
points. The server-list pong is the proxy's own session count and the capacity
in config, so a backend with LAN visibility off still shows the right numbers.

## Docker release image

Download `gobds-docker-linux-amd64.tar.gz` from a Forgejo release and run
`docker load --input gobds-docker-linux-amd64.tar.gz`. The archive loads as
`gobds:<release tag>`. Mount the configuration and publish the ports for the
listeners you use, as shown in `docker-compose.yaml`.

## Gameplay session reporting

Set `GAME_SESSIONS_URL` to the site's HTTPS ingest endpoint (for example,
`https://api.pokebedrock.com/internal/game-sessions`), `GAME_SESSIONS_TOKEN` to
its dedicated ingest credential, and `GAME_SESSIONS_WORLDS` to a comma-separated
allowlist of production world names. The manager passes these environment
variables to the fleet proxy only. Apply new settings by recreating the proxy
container. Leave them unset on development and standalone proxies that should
not report.

An authenticated player who finishes spawning on a configured world gets one
session UUID. Disconnects and transfers end the connection on that world.
A successful connection to a new world starts a new UUID under the same XUID.
The default feed carries the UUID, XUID, world and observation times. The hub
and connections that fail before completing spawn are outside this measurement.

Set `GAME_SESSIONS_CLIENT_DIMENSIONS=true` on the proxy to include client-reported
language, Bedrock device OS and game version for staff aggregates. Enable it
after the website ingester accepts the optional fields. Unsupported fields are
omitted. The feed excludes IP addresses, device identifiers and device models.

Set `GAME_SESSIONS_COUNTRY_DB` to an absolute path to a provisioned, local
GeoLite2-Country, GeoIP2-Country or DB-IP Country Lite MMDB. The proxy reads
country codes for eligible direct RakNet peers. NetherNet and unresolved addresses remain
unknown. The proxy reads the database at startup. Replace the host file atomically
and recreate the proxy to activate an update. The proxy sends only the country code
and makes no geolocation network requests.

When using DB-IP Country Lite, credit [IP Geolocation by DB-IP](https://db-ip.com)
on dashboards that display the results. See the [DB-IP Country Lite download and
CC BY 4.0 terms](https://db-ip.com/db/download/ip-to-country-lite).

The proxy sends joins and disconnects in batches every five seconds and reports
connected sessions and world coverage roughly once a minute, including for empty
worlds. Failed deliveries retry in memory. Close records are retained for up to
24 hours with a cap of 10,000 per world. The game continues during a reporting
outage. Graceful shutdown attempts one final flush. An abrupt proxy exit can
lose unsent observations. The last delivered heartbeat bounds measured playtime
when no disconnect arrives.

## Join performance metrics

GoBDS emits one JSON line of type `join_metrics` and `schema_version` 1 to
standard output per world per minute. A graceful stop emits the final partial
interval. Use `started_at` and `ended_at` to group the data. The report contains
no player identifiers, addresses, or packet payloads.

Each transport reports `pack_negotiations_started` just before the proxy offers
its resource packs, and `accepted` after the client completes the pack handshake.
These are interval counts. A client can start negotiation in one interval and
finish it in another. Apart from the hub ticket counts below, failures before
the first pack offer are outside this measurement. So are transfer requests sent
by the hub and the client's terrain rendering.

With the hub authentication service enabled, `hub_tickets` counts what the check
before the packs did. It omits zero counts.

| | |
| --- | --- |
| `refused_before_packs_missing` | The hub had no ticket. Refused without a download. Not part of `accepted` or `outcomes`. |
| `refused_before_packs_expired` | The same, for a ticket that had run out. The hub reports this once per ticket, then calls it missing. |
| `undecided_before_packs` | The hub was slow, unreachable or gave another answer. The player continued to the check after the packs. |
| `expired_during_packs` | The ticket was good at login and gone after the packs. The player was let through. |

`outcomes.hub_auth_denied` counts refusals after the packs. Add the two
`refused_before_packs` counts for every player refused for lack of a ticket.

Use `outcomes.joined` to measure completed session starts and the other outcome
counts to identify the failing phase. `in_flight` shows post-accept joins still
pending at the end of the interval. `sessions_ended` counts forwarding sessions
that closed, including graceful shutdown. The latency histograms include
completed phases. They use exclusive lower and inclusive upper bounds from
`bucket_upper_bounds_ms`, with an overflow bucket after the final bound. The
backend dial includes the upstream voxel registry handshake. Client and backend
spawn run in parallel, so use `accepted_to_ready` for the combined latency.

### Interpreting sound and private login diagnostics

The optional world-level fields `level_sound_client_reads` and
`level_sound_backend_decodes` count decoded LevelSoundEvent classes by
direction. The client reader counts events before relay handling. The private
decoder counts events from the game, including events that may be queued or
rejected. Draining an admission queue does not count the same event again.
Each field omits zero buckets. Unrecognized names map to `other`.

A managed backlog rejection also includes `pending_level_sounds` if it
contained any. This counts attempts on the private side, including a rejected
packet. It overlaps the world counters and can span multiple minutes.
Do not add the two directions or infer the original producer. A single
client event can be echoed to multiple connections by the game.

A failed private dial logs `dial_decoded` in fixed milestone order, excluding
packets deferred before decoding. When a Disconnect was decoded before the
dial ended, `disconnect_reason` reports the protocol enum (−1 for unassigned
values) and `disconnect_hidden` reports the screen flag. The error category
replaces free-form transport text. No disconnect text, address, packet body
or player identifier is part of these new diagnostics.

## Why the packets stop here

The Script API runs after BDS has accepted an action, and some client actions
never become a script event at all. gobds is on the wire.

A denied claim action is removed from the packet. A break or place outside the
world border is removed too. Chunks outside that border are not forwarded. A
hold-to-interact that repeats every tick is dropped, so the script engine does
not pay for it. A melee swing at a painting, armor stand, or cushion inside a
claim is stripped from the movement packet on 1.26.60, where that swing carries
no entity id and the script `entityHurt` path never runs. The movement packet
itself still goes through.

Claim data comes from an HTTP endpoint and is stored as an immutable snapshot.
A snapshot older than `MaxSnapshotAge` fails open and the action is passed to
BDS. A panic in the claim path fails open the same way. Pickup cannot be
enforced here: Bedrock resolves item pickup on the server, and the client only
hears about it afterwards.

Chat, commands, forms, and inventory have size caps. With
`[TrafficProtection] Enforce = true`, rate excess is dropped. The default is
observe and count.

## What a session does

1. The client joins the public listener. RakNet is always on. NetherNet
   (WebRTC, Bedrock 26.50 and later) is optional and sits beside it: signaling
   on the game port's TCP, ICE on `UDPPort`. Clients that fail ICE do not fall
   back inside this proxy. RakNet is a second listener, not a retry of the
   same join.
2. Optional gates run before BDS is dialed: a duplicate-XUID reject, a VPN
   check, a hub authentication service ("join through the hub"), the whitelist,
   and reserved slots for whitelisted names. The hub is also asked once during
   login, for up to 2.5 seconds, so a player without a ticket is refused before
   downloading packs. Without a clear answer the player continues, and the gate
   after the packs decides. A ticket that was good at login may run out during
   the download: that one connection is still let in for up to 15 minutes.
3. gobds dials BDS with that client's identity. Upstream transport defaults to
   RakNet. `Transport = "nethernet"` dials BDS over NetherNet instead, and
   `RemoteAddress` is then the BDS signaling address.
4. Handled packets pass through a handler. Cancel means the other side never
   sees that packet. Everything else is forwarded.
5. The behavior pack publishes its command catalog as chat, prefixed
   `[PROXY_SYSTEM][COMMANDS]=`. A catalog bigger than one Text packet is split
   into `[PROXY_SYSTEM][COMMANDS:i/n]=` chunks. gobds reassembles them, merges
   them into `AvailableCommands`, and drops the vanilla entry when a pack
   command uses the same name. Otherwise BDS runs vanilla.
6. A pack command the client runs is forwarded to BDS as chat with a leading
   `-`, and the original command packet is cancelled. Vanilla commands the
   pack does not shadow pass through. `me`, `tell`, `w`, and `msg` are
   dropped.
7. Disconnect removes the session. The advertised player count is the live set
   across every listener on that server, RakNet and NetherNet together.

```mermaid
sequenceDiagram
  participant Client
  participant Gobds
  participant BDS
  Client->>Gobds: join
  Gobds->>BDS: dial with the client's identity
  BDS-->>Gobds: "[PROXY_SYSTEM][COMMANDS]"
  Gobds-->>Client: AvailableCommands
  Client->>Gobds: break a claimed block
  Note over BDS: that packet never arrives
  Client->>Gobds: a pack command
  Gobds->>BDS: chat, leading "-"
```

## Also on the session

| | |
| --- | --- |
| Resource packs | Served by the proxy from `[[Resources.Packs]]`. Clients do not receive BDS world packs. Each offer can require a minimum memory tier and a language. Filters are AND-ed. Tier `0` and an empty language match everyone. Index 0 is the highest priority. |
| Item runtime IDs | Written to `item-registry-<server>.json` from the registry BDS sent. Add-on item IDs follow the host's directory order, so each machine's map is its own. |
| XUID | Managed worlds verify the authenticated client through a scoped broker before account admission. |
| Latency | Forwarded to BDS as `[PROXY_PING] <ms>` when it changes. |
| Name tags | `pokemon:` entities get a per-client translation of the name the server sent, which one name tag cannot do. Nicknames marked with the nick prefix are left alone. See [docs/name_tags.md](docs/name_tags.md). |
| AFK | Idle players are warned on a timer. Once the server is at or above `FullnessThreshold` (default 0.9), the longest-idle sessions are kicked first. |
| Claims, visually | With `DenyRenderingEnabled`, protected ground is drawn as deny blocks in the subchunks the client loads. |

Command registration, aliases, and the chunk format are in
[docs/Commands.md](docs/Commands.md). Claim payload shape is in
[docs/Claims.md](docs/Claims.md).

## Run

`config.toml` is gitignored. Start from the example:

```bash
cp config.example.toml config.toml
go run .
```

Point each server's `LocalAddress` at the port players use, and `RemoteAddress`
at BDS.

```toml
[[Network.Servers]]
Name = 'survival'
LocalAddress = '0.0.0.0:19132'
RemoteAddress = '127.0.0.1:19133'
Transport = 'raknet'
MOTD = 'survival'
MaxPlayers = 85

[Network.Servers.NetherNet]
Enabled = false
UDPPort = 19133
```

NetherNet needs TCP open on the game port and UDP open on `UDPPort`.
`TurnAddress` / `TurnSecret` add a coturn relay for clients behind symmetric
NAT. Empty means no TURN. `PublicIP` is an optional host ICE candidate.

A resource pack:

```toml
[[Resources.Packs]]
URL = 'https://example.com/pack.mcpack'
MinMemoryTier = 0
Language = ''
```

`URLResources` and `PathResources` still load, unfiltered, after `Packs`.

Claims, when you want them, are one HTTP endpoint per server:

```toml
[Network.Servers.ClaimService]
Enabled = true
URL = 'http://127.0.0.1:3001/api/database/world/table/claims'
Key = 'secret-key'

[Claims]
PrefilterEnabled = true
DenyRenderingEnabled = false
PollInterval = '15s'
MaxSnapshotAge = '45s'
```

The `Key` is sent as the raw `Authorization` header, no `Bearer` prefix.
Keep it in `config.toml`, not in git.

### Session identity publisher

`Network.Servers[].IdentityService` accepts `URL` and `Key` for that instance's
bds-manager identity assertion endpoint. Omit both to keep the publisher disabled.
Use HTTPS, or HTTP to a numeric loopback address; redirects are refused. The key
is the instance's **publisher** credential, never the addon's challenge credential.

The addon registers a short-lived challenge with manager, then sends it to its
own connection as `engine:identity_challenge`. gobds consumes that backend-origin
ScriptMessage, matches the backend entity ID and authenticated client name, and
publishes the authenticated incoming connection's XUID. Client-origin challenges
are consumed without publishing. The broker validates nonce, instance, boot,
addon session, entity, name and expiry before emitting a fixed console assertion.
No assertion or credential is written into player chat.

Managed deployment requires a matching manager, proxy and addon. Keep older
worlds pinned to their previous proxy until they upgrade together. This build
does not emit an encrypted chat identity or read an encryption key.

On backend spawn the proxy reads the challenge while the client is loading.
The addon confirms verification with `engine:identity_verified`. Once the
client finishes initialization, the proxy publishes the ready phase for this
same session. The addon checks moderation and account data before returning
`engine:identity_admitted`. Neither the broker's HTTP response nor the client
spawn alone starts gameplay accounting. A closed backend or failed admission
ends the join before a game session is recorded. Unrelated backend packets
retain their order and pass through normal packet handlers after admission.

Pending admission queues are local to each connection. Keep up to 131,072
packets within a 48 MiB budget. All packet bodies count toward that budget.
Each fixed-size MoveActorDelta or MoveActorAbsolute costs an additional
128 bytes. The first 32,768 other packets keep their existing body-only
charge. For every other packet beyond that point, also charge an estimate
of decoded storage, including nested values and slice capacity. Actual
process memory also includes the initial decoded objects, allocator and
transport overhead, and other sessions.

Replay passes the original decoded objects to normal session handlers in
order and flushes the client between 512-packet pages. This preserves partial
map updates and player-list changes even when initialization is slow.

A successful join that exceeds 32,768 ordinary packets emits one
`managed extended prefix admitted` record with aggregate counts and sizes.
It marks admission before replay. It cannot establish that replay completed.
Smaller joins omit this record.

When a boundary is reached, the connection still fails closed. A managed
backlog warning identifies the limit and gives the packet IDs contributing
the most attempted packets and body bytes. Counts include the rejected
attempt unless named held. No payloads or identities are stored in these
diagnostics.
