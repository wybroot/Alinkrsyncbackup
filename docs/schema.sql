-- 评审草案。仅在空 SQLite 数据库验证，正式迁移另行版本化。
PRAGMA foreign_keys = ON;
BEGIN;
CREATE TABLE credentials (
  id TEXT PRIMARY KEY NOT NULL,
  purpose TEXT NOT NULL CHECK(purpose IN ('pull','restore','storage','notify','database')),
  secret_ref TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE hosts (
  id TEXT PRIMARY KEY NOT NULL,
  name TEXT NOT NULL UNIQUE,
  endpoint TEXT NOT NULL,
  host_key TEXT NOT NULL,
  pull_credential TEXT REFERENCES credentials(id)
);
CREATE TABLE pools (
  id TEXT PRIMARY KEY NOT NULL,
  name TEXT NOT NULL UNIQUE,
  driver TEXT NOT NULL CHECK(driver IN ('local','nas','sftp','s3')),
  repository_id TEXT NOT NULL UNIQUE,
  config_json TEXT NOT NULL CHECK(json_valid(config_json)),
  credential_id TEXT REFERENCES credentials(id),
  probe_json TEXT CHECK(json_valid(probe_json))
);
CREATE TABLE jobs (
  id TEXT PRIMARY KEY NOT NULL,
  name TEXT NOT NULL UNIQUE,
  host_id TEXT REFERENCES hosts(id),
  upstream_job_id TEXT REFERENCES jobs(id),
  pool_id TEXT NOT NULL REFERENCES pools(id),
  revision INTEGER NOT NULL DEFAULT 1 CHECK(revision > 0),
  config_json TEXT NOT NULL CHECK(json_valid(config_json)),
  status TEXT NOT NULL CHECK(status IN ('disabled','enabled','archived')),
  next_due_at INTEGER,
  CHECK((host_id IS NULL) <> (upstream_job_id IS NULL)),
  CHECK(upstream_job_id IS NULL OR upstream_job_id <> id)
);
CREATE INDEX due_jobs ON jobs(next_due_at) WHERE status='enabled';
CREATE TABLE runs (
  id TEXT PRIMARY KEY NOT NULL,
  job_id TEXT NOT NULL REFERENCES jobs(id),
  pool_id TEXT NOT NULL REFERENCES pools(id),
  trigger_key TEXT NOT NULL,
  config_json TEXT NOT NULL CHECK(json_valid(config_json)),
  snapshot_id TEXT NOT NULL UNIQUE,
  state TEXT NOT NULL CHECK(state IN ('queued','running','retry_wait','canceling','reconciling','succeeded','failed','canceled')),
  phase TEXT NOT NULL,
  progress_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(progress_json)),
  created_at INTEGER NOT NULL,
  ended_at INTEGER,
  UNIQUE(job_id,trigger_key),
  UNIQUE(snapshot_id,id,job_id,pool_id)
);
CREATE UNIQUE INDEX one_active_run ON runs(job_id)
  WHERE state IN ('queued','running','retry_wait','canceling','reconciling');
CREATE TABLE attempts (
  id TEXT PRIMARY KEY NOT NULL,
  run_id TEXT NOT NULL REFERENCES runs(id),
  attempt_no INTEGER NOT NULL CHECK(attempt_no > 0),
  started_at INTEGER NOT NULL,
  ended_at INTEGER,
  exit_code INTEGER,
  error_code TEXT,
  UNIQUE(run_id,attempt_no)
);
CREATE TABLE snapshots (
  id TEXT PRIMARY KEY NOT NULL,
  run_id TEXT NOT NULL UNIQUE,
  job_id TEXT NOT NULL,
  pool_id TEXT NOT NULL,
  locator TEXT NOT NULL,
  manifest_sha256 TEXT NOT NULL CHECK(length(manifest_sha256)=64 AND manifest_sha256 NOT GLOB '*[^0-9a-f]*'),
  data_at INTEGER NOT NULL,
  committed_at INTEGER NOT NULL,
  verified_at INTEGER,
  status TEXT NOT NULL CHECK(status IN ('ready','suspect','expiring','deleting','deleted')),
  pinned INTEGER NOT NULL DEFAULT 0 CHECK(pinned IN (0,1)),
  purge_after INTEGER,
  FOREIGN KEY(id,run_id,job_id,pool_id) REFERENCES runs(snapshot_id,id,job_id,pool_id),
  UNIQUE(pool_id,locator)
);
CREATE INDEX snapshot_history ON snapshots(job_id,status,data_at DESC);
CREATE TABLE replication_items (
  replica_job_id TEXT NOT NULL REFERENCES jobs(id),
  origin_snapshot_id TEXT NOT NULL REFERENCES snapshots(id),
  state TEXT NOT NULL CHECK(state IN ('pending','copying','failed','verified','abandoned')),
  target_snapshot_id TEXT UNIQUE REFERENCES snapshots(id),
  logical_sha256 TEXT NOT NULL CHECK(length(logical_sha256)=64 AND logical_sha256 NOT GLOB '*[^0-9a-f]*'),
  created_at INTEGER NOT NULL,
  CHECK((state='verified')=(target_snapshot_id IS NOT NULL)),
  CHECK(target_snapshot_id IS NULL OR target_snapshot_id <> origin_snapshot_id),
  PRIMARY KEY(replica_job_id,origin_snapshot_id)
);
CREATE TABLE restore_targets (
  id TEXT PRIMARY KEY NOT NULL,
  host_id TEXT NOT NULL REFERENCES hosts(id),
  root_ref TEXT NOT NULL,
  credential_id TEXT NOT NULL REFERENCES credentials(id),
  UNIQUE(host_id,root_ref)
);
CREATE TABLE restores (
  id TEXT PRIMARY KEY NOT NULL,
  snapshot_id TEXT NOT NULL REFERENCES snapshots(id),
  actor_id TEXT NOT NULL,
  request_key TEXT NOT NULL,
  mode TEXT NOT NULL CHECK(mode IN ('isolated','original','alternate')),
  target_id TEXT REFERENCES restore_targets(id),
  plan_json TEXT NOT NULL CHECK(json_valid(plan_json)),
  state TEXT NOT NULL CHECK(state IN ('queued','running','succeeded','partial','failed','canceled','reconciling')),
  result_json TEXT CHECK(json_valid(result_json)),
  created_at INTEGER NOT NULL,
  CHECK((mode='isolated')=(target_id IS NULL)),
  UNIQUE(actor_id,request_key)
);
CREATE TABLE snapshot_leases (
  snapshot_id TEXT NOT NULL REFERENCES snapshots(id),
  owner_id TEXT NOT NULL,
  purpose TEXT NOT NULL CHECK(purpose IN ('restore','verify','basis','download','replicate')),
  heartbeat_at INTEGER NOT NULL,
  PRIMARY KEY(snapshot_id,owner_id,purpose)
);
CREATE TABLE events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  resource_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  payload_json TEXT NOT NULL CHECK(json_valid(payload_json)),
  created_at INTEGER NOT NULL
);
CREATE INDEX resource_events ON events(resource_id,seq);
CREATE TABLE audit (
  id TEXT PRIMARY KEY NOT NULL,
  actor_id TEXT NOT NULL,
  action TEXT NOT NULL,
  resource_id TEXT NOT NULL,
  result TEXT NOT NULL,
  request_id TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE outbox (
  id TEXT PRIMARY KEY NOT NULL,
  event_seq INTEGER NOT NULL REFERENCES events(seq),
  channel_id TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_try_at INTEGER,
  delivered_at INTEGER,
  UNIQUE(event_seq,channel_id)
);
COMMIT;
