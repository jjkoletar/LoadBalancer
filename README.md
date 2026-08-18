# LoadBalancer

A Fastly Compute service that balances traffic across two groups of backends.
Both groups reach **the same servers over different ISPs**:

- **Group A** — primary path. Weighted round robin across its backends.
- **Group B** — failover path. Weighted round robin across its backends.
- **A → B** — a failover, not a balance. Group B sees traffic only when group A
  cannot serve the request.

Everything operational — backend membership, weights, and the site-wide
maintenance flag — lives in a **Config Store**, so it changes without a
deploy.

## How a request is routed

1. **Maintenance gate.** If `maintenance` is true, every request gets a
   `503` with `Retry-After`, except clients in `maintenance_allow_ips`.
2. **Pick the group.** Group A is used unless every one of its backends is
   failing its Fastly health check, in which case group B is used.
3. **Pick a backend.** Within the group, a weighted draw over the backends
   that are healthy and not drained.
4. **Fail over.** A connection error, or a response listed in
   `retry_on_status`, moves on to the next backend — the rest of group A
   first, then group B — up to `max_attempts`.
5. If nothing anywhere is healthy, the unhealthy backends are tried anyway
   rather than returning a blind `503`.

Health comes from Fastly's own backend health checks (`Backend.Health()`),
which is why backends must be **defined on the service** rather than created
dynamically — dynamic backends have no health checks, and health checks are
what make the A→B failover automatic.

### About "round robin"

Each request runs in its own Compute instance with no memory of the previous
one, so a true round robin cursor would need a KV Store read *and* write on
every request. Instead each request draws its backend with probability
proportional to weight, which produces the same traffic split in aggregate
without that per-request cost. `internal/lb/select.go` is where a strict
cursor would go if per-request rotation ever becomes a hard requirement.

## Configuration

Config Store name: **`loadbalancer_config`** (must be linked to the service
under exactly that name).

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `group_a` | yes | — | Primary group membership and weights |
| `group_b` | no | empty | Failover group membership and weights |
| `shield` | no | empty (disabled) | Optional Fastly shield POP name for encrypted tunnelling before origin routing |
| `maintenance` | no | `false` | Takes the entire site offline |
| `maintenance_message` | no | generic text | Body returned while offline |
| `maintenance_retry_after` | no | `300` | `Retry-After` seconds; `0` omits the header |
| `maintenance_allow_ips` | no | empty | Client IPs that bypass maintenance mode |
| `retry_on_status` | no | `500,502,503,504` | Statuses treated as a failed attempt |
| `max_attempts` | no | `4` | Backend sends per client request, across both groups |
| `debug_headers` | no | `false` | Adds `X-LB-Group` / `X-LB-Backend` / `X-LB-Attempt` |
| `status_path` | no | empty | Serves a JSON health summary at this path |
| `log_endpoint` | no | empty | Mirrors decision logs to a real-time logging endpoint |
| `max_replay_body_bytes` | no | `2097152` | Largest body buffered for retry |

Booleans accept `true/false`, `1/0`, `yes/no`, `on/off`, `enabled/disabled`.

Every key is read fresh on every request, so a change takes effect on the next
request with no deploy and no purge. A key that is absent falls back to its
default; a key that is present but malformed is a hard error (see
[Validation](#validation)).

### Key reference

#### `group_a` — required

Membership and weights for the primary group, in either the shorthand or JSON
form described under [Group format](#group-format). This is the only required
key: with no group A there is nowhere to send traffic, so the service returns
`503` rather than guessing.

#### `group_b`

Membership and weights for the failover group, same format as `group_a`. Leave
it empty for a single-group setup — the service then simply has no failover
path, and exhausting group A returns `503`.

Group B is **not** part of the balance. It receives traffic only when group A
cannot serve the request: either every group A backend is failing its health
check, or every group A backend was tried and failed.

#### `shield`

Optional Fastly shield POP name, for example `amsterdam-nl`. When set, edge POPs
first tunnel the request to that shield POP, which then runs the normal load
balancer logic toward the origin backends. The value is trimmed before use; an
empty or absent value disables shielding.

#### `maintenance`

Boolean. When true, every request is answered with `503`, the
`maintenance_message` body, and `Cache-Control: no-store` — no backend is
contacted at all. Clients listed in `maintenance_allow_ips` skip the gate and
are routed normally.

#### `maintenance_message`

The plain-text body returned while maintenance mode is on. Defaults to a
generic "temporarily offline" sentence. It is sent as
`text/plain; charset=utf-8`; there is no HTML template.

#### `maintenance_retry_after`

Non-negative integer seconds for the `Retry-After` header on maintenance
responses. Defaults to `300`. Set it to `0` to omit the header entirely — do
that when you cannot estimate the window, rather than advertising a number you
will miss.

#### `maintenance_allow_ips`

Comma-separated client IPs that bypass maintenance mode, so operators can
verify the site while it is offline to everyone else:

```
203.0.113.7, 198.51.100.22
```

Matching is a case-insensitive comparison against the client IP with any port
stripped, so an IPv6 address must be written exactly as Fastly reports it.
CIDR ranges are not supported. An empty value means nobody bypasses the gate.

#### `retry_on_status`

Comma-separated HTTP status codes that count as a failed attempt and move the
request on to the next backend. Defaults to `500,502,503,504`. Each value must
be a valid status code (100–599).

A response with one of these statuses is discarded and the next candidate is
tried. If the attempt budget runs out first, the last such response is what the
client gets — the balancer does not manufacture its own error when an origin
did answer.

Narrow this list if your origins use a listed status meaningfully. A `503` that
your application returns on purpose will otherwise be retried across every
backend before it reaches the client.

#### `max_attempts`

Positive integer cap on backend sends per client request, counted **across both
groups**. Defaults to `4`. The effective number of attempts is the smaller of
this value and the number of available candidates, so a value larger than the
total backend count simply means "try them all".

This is the knob that bounds worst-case latency: `max_attempts` connection
timeouts happen in series before the client gets an answer. Lowering it below
the size of group A means a request can exhaust its budget without ever
reaching group B.

#### `debug_headers`

Boolean, default false. Adds three headers to every proxied response,
describing the attempt that actually produced it:

| Header | Example | Meaning |
| --- | --- | --- |
| `X-LB-Group` | `A` | Group the serving backend came from |
| `X-LB-Backend` | `origin_a2` | Backend that served the response |
| `X-LB-Attempt` | `3` | Which attempt this was, counting from 1 |

An `X-LB-Attempt` above `1` means earlier backends failed. These headers are
visible to clients, so they expose your backend names — useful while
diagnosing, worth turning off afterwards.

#### `status_path`

When set to a non-empty path (a leading `/` is added if you omit it), that path
serves a JSON summary of what the balancer currently sees instead of being
proxied. Disabled unless set. See
[Check what the balancer currently sees](#common-operations).

#### `log_endpoint`

Name of a Fastly real-time logging endpoint defined on the service. When set,
every routing decision is mirrored there as well as to stdout. Leave empty and
the decisions go only to stdout, visible in `fastly log-tail`.

Each attempt logs one line, and a request that never gets a usable response
logs a summary:

```
lb: attempt 1 group A backend origin_a1 health healthy: send error: connection timed out
lb: attempt 2 group A backend origin_a2 health healthy: status 503, retrying
lb: attempt 3 group B backend origin_b1 health healthy: status 503, no attempts left
lb: exhausted 3 of 3 attempt(s) (groups A, B), last was group B backend origin_b1 status 0
```

`no attempts left` marks a failing response that was served anyway because the
budget ran out. In the summary line, `status 0` means that attempt got no
response at all, and the group list reports the groups actually tried — so a
request that never left group A does not claim a failover it did not make.

#### `max_replay_body_bytes`

Non-negative integer. The largest request body buffered in memory so it can be
replayed on a retry; defaults to `2097152` (2 MiB). See
[Request bodies and retries](#request-bodies-and-retries).

### Validation

A malformed value is a hard error, not a silent default: the service logs the
problem and returns `503` for every request until the value is fixed. That is
deliberate — a typo in a weight or a status list should fail loudly rather than
quietly sending traffic somewhere unintended.

Rejected at load time: a non-boolean where a boolean is expected, a negative or
non-numeric `maintenance_retry_after` / `max_replay_body_bytes`, a
`max_attempts` below `1`, a `retry_on_status` entry outside 100–599 or an empty
list, a group with no backends, a backend with no name, a duplicate backend
name within a group, a negative weight, and both groups being empty of
non-zero weights.

Note that backend *names* are not validated at load time — they are checked
against the service when a request is routed. A name that matches no backend on
the service is logged and dropped from the rotation for that request.

### Group format

Either the shorthand, which is easiest to edit in the Fastly UI:

```
origin_a1=10, origin_a2=5, origin_a3=1
```

or JSON, if you prefer it:

```json
[{"name":"origin_a1","weight":10},{"name":"origin_a2","weight":5}]
```

The names must match backends defined on the Fastly service. Omitting `=N`
in the shorthand form defaults the weight to `1`.

**Weight `0` drains a backend**: it stays configured and visible in the status
endpoint but receives no traffic. This is the way to pull a single origin out
of rotation without editing the membership list.

A malformed value is a hard error — the service returns `503` rather than
silently falling back to a default and sending traffic somewhere unintended.

## Common operations

**Take the site offline**

```sh
fastly config-store-entry update --store-id <id> --key maintenance --value true
```

Set `maintenance_allow_ips` to your own IP first if you want to keep checking
the site while it is offline to everyone else.

**Fail everything to group B** — set every group A weight to `0`, or empty
`group_a`'s backends of weight. (Normal ISP failure needs no action; health
checks handle it.)

**Drain one origin** — set its weight to `0`.

**Check what the balancer currently sees** — set `status_path` (e.g.
`/__lb/status`) and request it:

```json
{
  "maintenance": false,
  "serving_group": "A",
  "attempt_order": [
    {"backend":"origin_a1","group":"A","weight":10,"health":"healthy"},
    {"backend":"origin_a2","group":"A","weight":5,"health":"healthy"},
    {"backend":"origin_b1","group":"B","weight":1,"health":"healthy"}
  ]
}
```

The path is only served when configured, so it is not exposed by default.
Treat it as an internal endpoint and gate it at the service edge if the value
is guessable.

## Cache isolation

Every backend request carries an overridden cache key that includes the backend
name, so each origin gets its own cache namespace. One origin can never serve a
response another origin produced, and a retry after a failover fetches fresh
from the new backend instead of reusing what the failing one had cached.

The trade-off is hit ratio: a URL is now cached once per backend rather than
once overall, so the miss rate scales with the number of backends in rotation,
and origin fill traffic rises accordingly.

The key is a SHA-256 of the request host, the request URI, and the backend
name. Fastly exposes no way to read the key it would have generated, so that
default is reconstructed from the same inputs. Two consequences worth knowing:

- The request method is deliberately excluded, matching Fastly's behaviour of
  answering a HEAD from a cached GET.
- Anything a service-level key would have added (custom VCL, for example) is
  not reflected. `Vary` still applies on top of this key as normal.

## Request bodies and retries

Bodies up to `max_replay_body_bytes` (2 MiB by default) are buffered so a
retry can replay them. Larger bodies are streamed to the first backend chosen
and are **not** retried — an upload cannot be replayed once it has been sent.
Raise the limit if large uploads need failover coverage, keeping the Compute
memory limit in mind.

## Development

```sh
go test ./...                      # config parsing, weight distribution, routing
fastly compute build               # builds bin/main.wasm
fastly compute serve               # local server on :7676
fastly compute publish             # build, deploy, and link the Config Store
```

`fastly.toml` carries a `[local_server]` block with backends and an inline
Config Store, so `fastly compute serve` works with no setup. Health checks do
not run locally — every backend reports `unknown` health — so locally the
failover is exercised by connection failures rather than by health state. One
of the local backends points at an unroutable address on purpose so you can
watch a failover happen.

To deploy, `fastly compute publish` will prompt to create the
`loadbalancer_config` Config Store from the `[setup]` block in `fastly.toml`.
Then define the group A and group B backends on the service **with health
checks attached**, and set the group keys to match those backend names.

## Layout

| Path | What it holds |
| --- | --- |
| `main.go` | Entry point: opens the Config Store, builds a router, serves |
| `internal/lb/config.go` | Config Store keys, parsing, validation |
| `internal/lb/select.go` | Weighted selection within a group |
| `internal/lb/proxy.go` | Health checks, failover send loop, maintenance, status |
