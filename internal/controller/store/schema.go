package store

// schemaDDL is the base schema plus the additions the controller
// needs (host load/seat columns, sessions, ledger, lease history).
//
// Lease storage design: fleet_host_leases is keyed (hid, slot_index),
// so it only ever holds UNRELEASED leases. Releasing or expiring a lease
// copies the finished row (with released_at and release_reason) into
// fleet_lease_history and deletes it from fleet_host_leases, so a slot can be
// leased again. The epoch counter survives in fleet_lease_epochs
// (hid, slot_index, last_epoch), bumped inside the Acquire transaction, so the
// epoch is monotonic per slot across release and re-acquire.
//
// Timestamps are RFC3339 UTC text written with a fixed nine-digit fraction
// ("2006-01-02T15:04:05.000000000Z"), which is valid RFC3339Nano and sorts
// lexicographically in time order.
const schemaDDL = `
CREATE TABLE IF NOT EXISTS fleet_provider_spend (
 placement_id TEXT PRIMARY KEY REFERENCES fleet_placements(placement_id),
 provider TEXT NOT NULL, account_slot TEXT NOT NULL, session_id TEXT NOT NULL,
 observed_at TEXT, usd REAL, source TEXT, final INTEGER NOT NULL DEFAULT 0,
 UNIQUE(provider, account_slot, session_id)
);
CREATE TABLE IF NOT EXISTS fleet_job_exits (placement_id TEXT PRIMARY KEY, core_json TEXT NOT NULL);

CREATE TABLE IF NOT EXISTS fleet_hosts (
  hid            TEXT PRIMARY KEY,
  registry_name  TEXT NOT NULL,
  ssh_alias      TEXT NOT NULL DEFAULT '',
  tailnet_ip     TEXT NOT NULL DEFAULT '',
  magicdns       TEXT NOT NULL DEFAULT '',
  tag            TEXT NOT NULL CHECK(tag IN ('agent-host','mobile','svc','unknown')),
  state          TEXT NOT NULL CHECK(state IN ('unverified','active','draining','mobile','offline')),
  verified_at    TEXT,
  verify_digest  TEXT NOT NULL DEFAULT '',
  agent_version  TEXT NOT NULL DEFAULT '',
  heartbeat_at   TEXT,
  load1          REAL NOT NULL DEFAULT 0,
  nproc          INTEGER NOT NULL DEFAULT 0,
  seats_total    INTEGER NOT NULL DEFAULT 0,
  state_since    TEXT NOT NULL,
  state_reason   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS fleet_host_labels (
  hid TEXT NOT NULL REFERENCES fleet_hosts(hid),
  axis TEXT NOT NULL CHECK(axis IN ('cpu','mem','gpu','host','net','st')),
  value TEXT NOT NULL,
  observed_at TEXT NOT NULL,
  probe_digest TEXT NOT NULL,
  PRIMARY KEY (hid, axis)
);
CREATE TABLE IF NOT EXISTS fleet_host_seats (
  hid TEXT NOT NULL REFERENCES fleet_hosts(hid),
  slot_index INTEGER NOT NULL CHECK(slot_index >= 0),
  class_set TEXT NOT NULL,
  published_at TEXT NOT NULL,
  retired INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hid, slot_index)
);
CREATE TABLE IF NOT EXISTS fleet_host_leases (
  hid TEXT NOT NULL,
  slot_index INTEGER NOT NULL,
  placement_id TEXT NOT NULL UNIQUE,
  epoch INTEGER NOT NULL,
  holder TEXT NOT NULL,
  unit TEXT NOT NULL,
  acquired_at TEXT NOT NULL,
  heartbeat_at TEXT NOT NULL,
  ttl_s INTEGER NOT NULL DEFAULT 90,
  released_at TEXT,
  release_reason TEXT,
  PRIMARY KEY (hid, slot_index),
  FOREIGN KEY (hid, slot_index) REFERENCES fleet_host_seats(hid, slot_index)
);
CREATE TABLE IF NOT EXISTS fleet_lease_history (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  hid TEXT NOT NULL,
  slot_index INTEGER NOT NULL,
  placement_id TEXT NOT NULL,
  epoch INTEGER NOT NULL,
  holder TEXT NOT NULL,
  unit TEXT NOT NULL,
  acquired_at TEXT NOT NULL,
  heartbeat_at TEXT NOT NULL,
  ttl_s INTEGER NOT NULL DEFAULT 90,
  released_at TEXT,
  release_reason TEXT
);
CREATE INDEX IF NOT EXISTS fleet_lease_history_placement ON fleet_lease_history(placement_id);
CREATE TABLE IF NOT EXISTS fleet_lease_epochs (
  hid TEXT NOT NULL,
  slot_index INTEGER NOT NULL,
  last_epoch INTEGER NOT NULL,
  PRIMARY KEY (hid, slot_index)
);
CREATE TABLE IF NOT EXISTS fleet_placements (
  placement_id TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK(kind IN ('agent','job')),
  request_json TEXT NOT NULL,
  hid TEXT, slot_index INTEGER, unit TEXT,
  account_run_id TEXT,
  state TEXT NOT NULL CHECK(state IN ('QUEUED','RESERVED','LAUNCHING','RUNNING','START_UNKNOWN',
                                      'EXITED','FAILED','PREEMPTED','CANCELLED')),
  decision_json TEXT NOT NULL,
  launch_json TEXT,
  created_at TEXT NOT NULL, started_at TEXT, ended_at TEXT, exit_code INTEGER
);
CREATE INDEX IF NOT EXISTS fleet_placements_state ON fleet_placements(state);
CREATE TABLE IF NOT EXISTS fleet_sessions (
  hid TEXT NOT NULL,
  session_id TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  name_source TEXT NOT NULL DEFAULT '',
  tool TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  pid INTEGER NOT NULL DEFAULT 0,
  proc_start TEXT NOT NULL DEFAULT '',
  tmux TEXT NOT NULL DEFAULT '',
  job_id TEXT NOT NULL DEFAULT '',
  inbox TEXT NOT NULL CHECK(inbox IN ('uds','tmux','none')),
  seen_at TEXT NOT NULL,
  observed_at TEXT NOT NULL,
  PRIMARY KEY (hid, session_id)
);
CREATE TABLE IF NOT EXISTS fleet_sessions_meta (
  hid TEXT PRIMARY KEY,
  observed_at TEXT NOT NULL,
  received_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS fleet_ledger (
  placement_id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  hid TEXT NOT NULL,
  unit TEXT NOT NULL,
  account_slot TEXT,
  started_at TEXT,
  ended_at TEXT,
  exit_code INTEGER,
  cpu_s REAL,
  peak_rss_bytes INTEGER,
  io_bytes INTEGER,
  host_rate_usd_h REAL,
  model_spend_usd REAL,
  cost_usd REAL,
  cpu_class TEXT,
  mem_class TEXT,
  gpu_class TEXT,
  host_class TEXT,
  net_class TEXT,
  requester TEXT,
  budget_usd REAL,
  preempted INTEGER NOT NULL DEFAULT 0,
  preempted_by TEXT,
  st_classes TEXT NOT NULL DEFAULT '[]'
);
`
