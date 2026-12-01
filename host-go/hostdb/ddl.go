package hostdb

// ddl is instances.ts:24-99 VERBATIM (the template literal's text, its escaped backticks as backticks): the same
// tables, columns, WITHOUT ROWID and comments, so a Node home's host.db opens as it is and the TS HostDb
// opens a Go-written one.
const ddl = `
CREATE TABLE IF NOT EXISTS instances (
  handle            TEXT PRIMARY KEY,                 -- the BRC-169 handle's user part, e.g. martha
  domain            TEXT NOT NULL DEFAULT 'localhost',
  identity          TEXT,                             -- the instance's identity key, hex: the signer's child for the handle
  store             TEXT NOT NULL,                    -- its runtime.db, or rocksdb:<db dir> / sqlite:<db path>: its set (its handle) in the host's shared store
  tree              TEXT,                             -- the root CID of the directory last deployed into it (skein-host deploy)
  source            TEXT,                             -- that directory, for skein-host deploy --all
  knows             TEXT,                             -- JSON array of the handles this agent knows (its ROSTER.md); ["*"]: everyone; NULL: nobody
  status            TEXT NOT NULL DEFAULT 'enabled' CHECK (status IN ('enabled', 'disabled')),
  created_at        TEXT NOT NULL,
  topics            TEXT,                              -- JSON array: the overlay names (topics, lookup services) the host routes to it at the bare host (#137); NULL: none
  libp2p            TEXT,                              -- the host's choice of a libp2p node for it: 'on' (a node whatever its apps declare), 'off' (none, whatever they declare); NULL: a node when its apps subscribe, beacon or take liveness
  announced         TEXT                               -- the place <s>.<i>.<thread> of the last overlay admission whose gossip admit the host is done with (published, or counted done: no node); NULL: none yet
);
-- The fuel of calls (#40): per instance, caller (hex, or '' for none) and op (the route).
CREATE TABLE IF NOT EXISTS fuel_ledger (
  instance          TEXT NOT NULL,
  caller            TEXT NOT NULL,
  op                TEXT NOT NULL,
  calls             INTEGER NOT NULL DEFAULT 0,
  fuel              INTEGER NOT NULL DEFAULT 0,
  updated_at        TEXT NOT NULL,
  PRIMARY KEY (instance, caller, op)
) WITHOUT ROWID;
-- The broadcaster's subscription (#58): the last event id taken from each SSE stream (Last-Event-ID on resume).
CREATE TABLE IF NOT EXISTS stream_cursor (
  stream            TEXT PRIMARY KEY,                 -- the events URL
  last_id           TEXT NOT NULL,
  updated_at        TEXT NOT NULL
) WITHOUT ROWID;
-- The statuses already seen (#58): txid + txStatus + blockHash, so a redelivered one writes nothing; the
-- host-level ones (skein 0.9.0: not delivered into an instance) are recorded here too.
CREATE TABLE IF NOT EXISTS status_seen (
  txid              TEXT NOT NULL,
  status            TEXT NOT NULL,                    -- txStatus, a space, the block hash ('' if none)
  at                TEXT NOT NULL,
  PRIMARY KEY (txid, status)
) WITHOUT ROWID;
-- The broadcaster's queue (#58, #65, arc.ts): a transaction an instance broadcast (its broadcast event),
-- held until Arcade answers it taken or refused, tried again with backoff while it does not.
CREATE TABLE IF NOT EXISTS broadcast_queue (
  txid              TEXT PRIMARY KEY,
  body              BLOB NOT NULL,                    -- what goes to Arcade: Extended Format (arc.ts arcadeBody)
  instances         TEXT NOT NULL,                    -- JSON array: the instances that broadcast it
  attempts          INTEGER NOT NULL DEFAULT 0,
  next_at           INTEGER NOT NULL,                 -- ms: when it is posted (again)
  since             INTEGER NOT NULL,                 -- ms: when it was first queued (given up a day on)
  last_error        TEXT
) WITHOUT ROWID;
-- The host's settings (#90): key → value. ` + "`" + `host_skein` + "`" + `: the handle of the host skein.
CREATE TABLE IF NOT EXISTS host_settings (
  key               TEXT PRIMARY KEY,
  value             TEXT NOT NULL
) WITHOUT ROWID;
-- Overlay sync (the settled design, David 2026-10-30): per instance and overlay topic, the peers whose beats on
-- <topic>-live were kept, with the addresses the node knew for them; a restart dials them and asks at once.
CREATE TABLE IF NOT EXISTS topic_peers (
  handle            TEXT NOT NULL,
  topic             TEXT NOT NULL,                    -- the overlay topic (not its -live)
  peer_id           TEXT NOT NULL,                    -- the libp2p peer ID
  addrs             TEXT NOT NULL,                    -- JSON array of multiaddrs (may be empty)
  last_seen         INTEGER NOT NULL,                 -- ms: the last beat kept from it
  PRIMARY KEY (handle, topic, peer_id)
) WITHOUT ROWID;
-- The liveness tool's beats (#138, liveness.ts): per instance and liveness topic, the latest beat kept from each
-- sender, the frame as received; a start feeds them through the tool again (signature and window re-checked).
CREATE TABLE IF NOT EXISTS live_beats (
  handle            TEXT NOT NULL,
  topic             TEXT NOT NULL,                    -- the liveness topic (e.g. <topic>-live)
  sender            TEXT NOT NULL,                    -- the beat's identity key (hex)
  at                INTEGER NOT NULL,                 -- ms: the beat's own time
  peer_id           TEXT NOT NULL,                    -- the libp2p peer that published it
  frame             BLOB NOT NULL,                    -- the beacon frame (p2p.ts beaconFrame)
  PRIMARY KEY (handle, topic, sender)
) WITHOUT ROWID;`
