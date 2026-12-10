# Independent node agreement observations

`-agreement-config` or `STATUS_AGREEMENT_CONFIG` enables a separate
`node-agreement` component. Without a configuration, the component is absent;
ordinary endpoint liveness does not establish node agreement.

The configuration names two to eight node base URLs and independently accepted
chain, genesis, rollup-file, manifest and epoch fingerprints. Obtain these pins
from a separately verified release and operator acceptance process. Never copy
them from the endpoints being tested to make an alert disappear.

`agreement.example.json` contains public synthetic fixture values and reserved
`.invalid` hosts. Copy it to a local configuration and replace every pin and URL
before use. A node base URL serves `/rpc`, `/api/info` and `/api/release`; a
gateway prefix such as `/zvm` may be included. The policy is fixed at startup.

## Accepted source-release cohorts

Schema 1 keeps its single `expected.manifestSha256` pin. Schema 2 permits a
controlled rolling deployment: `expected` contains only `chainId`,
`genesisHash`, `rollupSha256` and `epochSha256`, while a required root `releases`
array lists one to eight `{id, manifestSha256}` records. Each alias and digest
must be unique and bounded. Mixed schemas, missing/unknown fields, duplicate
pins, case aliases and empty inventories are refused. Node aliases and the
existing two-to-eight-node limit are unchanged.

`agreement-cohorts.example.json` demonstrates this schema with synthetic pins
and reserved `.invalid` hosts. Every cohort must be independently verified and
accepted before its digest is configured. The monitor does not query nodes to
learn allowed releases, trust keys or compatibility. All observed cohorts must
still reproduce the same pinned chain, genesis, raw rollup digest and epoch
fingerprint, and return the exact same common finalized block and prior anchors.
A majority or a group of nodes on one cohort cannot hide another configured
node's disagreement or explicit protocol hold.

Each node's accepted manifest must remain unchanged across the two identity
observations within a check. Switching even between two allowed cohorts during
that check is down and preserves both anchors; a later stable observation can
recover. Operational and stale-progress details include sorted cohort alias
counts. They omit node URLs and remote diagnostics.

Upgrading the policy schema, changing its allowed cohort set, retiring an old
release or switching endpoints does not change checkpoint scope or progress age.
The same chain/genesis/epoch must retain its SQLite row; a missing checkpoint
still requires explicit recovery/bootstrap authority. No database schema upgrade
or row migration is needed. A new reset epoch remains a separate retained scope.

Aliases express an independently accepted set, not version ordering. The monitor
does not infer upgrade/downgrade permission, execution capability or future fork
compatibility from their names. Retire an old cohort through an explicit reviewed
policy restart when appropriate. This monitoring allowlist does not authorize a
wallet to switch signing context, replace a pending operation or adopt a release.
Real old/new binary and execution-client rehearsals remain separate acceptance.

## Observe the loaded rollup configuration

Schema 3 uses the schema 2 cohort policy and requires
`expected.loadedRollupSha256`. Derive that pin with the reviewed Node source
and Go toolchain by parsing the accepted rollup file and computing SHA-256 of
`encoding/json.Marshal` of the resulting `rollup.Config`. Keep
`expected.rollupSha256` set to the signed release's exact file digest.

Each node must serve `GET /api/epoch` with observation schema 1. Both identity
reads check the loaded digest, L1 and L2 chain IDs and L2 genesis. The L1 ID
comes from the independently pinned release epoch. Missing or inconsistent
observations mark agreement down and preserve the checkpoint. Schema 3
uses the existing chain/genesis/epoch checkpoint across an upgrade. Schemas 1
and 2 continue to use the signed release and RPC observations supported by
their policies.

```sh
./zvm-status -agreement-config=agreement.json -db=status.db -agreement-bootstrap
./zvm-status -origin=https://gateway.example.invalid \
  -agreement-config=agreement.json -db=status.db -once
```

The first command is an explicit, one-shot initialization of a missing checkpoint
after the configured observations succeed. It exits without starting the server,
checking ordinary gateway components or loading/sending SMTP alerts. It cannot
replace an existing checkpoint and is not a repair or reset command. Normal
service and `-once` checks both use the existing checkpoint in `-db`; missing,
unsupported or damaged evidence is down and is never initialized automatically.
If a previously initialized database is missing, restore/review that evidence
instead of using bootstrap to make the component operational again.

Each node needs a unique public alias, used in status details and incidents.
Node URLs, configuration paths and remote diagnostics are excluded from probe
failure details. URLs cannot contain credentials, queries or fragments. Supply
operators' independently managed endpoints; different URLs cannot prove that
their operators, execution clients or data sources are independent.

## What an operational observation means

The prober checks each node's API identity, pinned release message, RPC chain ID,
genesis and finalized header. It hashes the domain-separated release message's
manifest body, checks its rollup-file digest, and independently recomputes the
epoch fingerprint against the configured pins. It does not learn trust keys or
accepted digests from a queried node, and it does not replace offline release
signature/quorum verification.

The common height is the minimum finalized height across all configured nodes.
Every node must return that exact numbered block, with matching hashes. Comparing
different nodes' latest heads would instead confuse ordinary progress differences
with divergence. Genesis-only agreement is insufficient and is refused.

The common block, captured finalized anchors and release identity are rechecked
within the check. A successful common block is saved in SQLite before it can be
reported operational. WAL mode, FULL synchronization, a short immediate
transaction, comparison with the previously observed record, commit acknowledgment
and read-back protect that transition. No database transaction spans an HTTP
request. Failed or uncertain persistence does not advance the in-memory anchor.

Checkpoint scope binds chain ID, genesis and the accepted epoch fingerprint.
Changing endpoints or a compatible source-release manifest does not forget the
same-epoch anchor. A separately accepted new reset epoch needs explicit bootstrap
and retains older epoch rows. Both the durable anchor and any older in-memory
anchor are checked again, including after a restart or another process's progress.
Conflicting or regressing finalized history does not replace them. A common height
that stops moving for three minutes is degraded; restart does not reset that age.

Any missing, malformed, oversized, unavailable or inconsistent observation is
down. There is no fallback from `finalized` to `latest`, no majority that hides a
configured node's disagreement, and no automatic adoption of a changed release.
The existing retry, incident, history and alert behavior applies to this component.

Both the ordinary ZVM API probe and every agreement identity recheck refuse an
explicit node `protocol.blocked` hold. A historical common block cannot hide it.
Present protocol state requires exact boolean `enforced` and `blocked` fields;
malformed, duplicate or aliased safety fields are down. Remote reasons are never
copied into incident details. Missing protocol state remains compatible with
legacy replies and does not establish activation enforcement or code capability.
Protocol failures preserve the previous durable and in-memory agreement anchor.

When the independently accepted manifest contains a protocol activation policy,
agreement requires the node to report active enforcement and the same policy
SHA-256 in both identity reads. A node that changes its policy observation
during the check preserves the previous checkpoint and reports down. Releases
with a legacy manifest inventory retain the explicit-hold checks described
above.

## Bounds and acceptance limits

Configuration is limited to 64 KiB and uses exact field names. Observations have
a 1 MiB body cap, bounded JSON nesting and duplicate-key/trailing-value refusal.
Requests use the probe's fifteen-second round deadline, a twelve-second client
timeout and a five-second response-header timeout. Redirects are refused. At most
eight nodes are checked concurrently, with one request per node at a time and
at most fourteen requests per node in a check for schemas 1 and 2. Schema 3
adds two requests per node for the loaded configuration.

Checkpoint rows and individual fields have explicit bounds. At most 64 epoch
scopes are retained, with no automatic eviction or history-pruning deletion.
Unsupported, malformed or oversized rows anywhere in this bounded table are
preserved and refuse checkpoint mutations. Repeated observations of the same
block do not rewrite its revision or progress time. Legacy history rows remain
available but cannot be promoted into an authoritative checkpoint.

This is an observation of independently selected endpoints, not an independently
authenticated NoM consensus or execution proof. A malicious node can lie, and
separate HTTP reads are not an atomic global snapshot. The release declaration
binds startup inputs in qualified node implementations; this probe does not
measure a running binary, image or process memory. Operators must rotate the
accepted epoch for every reset, including identical-genesis resets.

The checkpoint store assumes its file and SQLite/WAL storage remain under the
operator's control. Commit acknowledgment and a local process-termination fixture
do not establish power-loss, storage-controller, backup/restore or disk-replacement
qualification. The table is not authenticated against an operator who rewrites
the database. Real independent-node and old/new-binary fork rehearsals,
real-network unsupported-protocol rollout acceptance, committee signer agreement checks,
release acceptance and supported-platform qualification remain separate work.

`go test ./...` and `go test -race ./...` exercise the actual HTTP probes with
owned synthetic endpoints and a Go-produced public release vector. SQLite reopen,
write failures, concurrent writers and an owned child process killed after commit
are tested separately from real power-loss recovery. These tests do not run a
chain, contact real nodes or send an email. Authored CI is distinct from hosted
execution and deployment.

The `node-agreement` CI job checks out an exact Node and Core pair. Node
exports actual `/api/info`, `/api/release` and `/api/epoch` response bytes for
synthetic releases with and without a pinned activation policy. Status
serves those bytes over loopback with synthetic block headers. The checks
cover checkpoint advancement, disagreement with the supplied configuration
pin, and refusal when a release-pinned activation policy is unavailable,
disabled or different during the second observation.
