-- 将旧共享凭据迁入账号表，保留主机及两类修订。
ALTER TABLE provider_traffic_settings RENAME TO provider_traffic_settings_v3;
ALTER TABLE provider_traffic_hosts RENAME TO provider_traffic_hosts_v3;

CREATE TABLE provider_traffic_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    home_enabled INTEGER NOT NULL DEFAULT 0 CHECK (home_enabled IN (0, 1)),
    interval_minutes INTEGER CHECK (interval_minutes IS NULL OR typeof(interval_minutes) = 'integer')
);

CREATE TABLE provider_traffic_accounts (
    id TEXT PRIMARY KEY NOT NULL CHECK (id <> ''),
    settings_id INTEGER NOT NULL DEFAULT 1 REFERENCES provider_traffic_settings(id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK (provider GLOB '[a-z0-9]*' AND provider NOT GLOB '*[^a-z0-9-]*'),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    legacy INTEGER NOT NULL DEFAULT 0 CHECK (legacy IN (0, 1)),
    credential_ciphertext TEXT,
    credential_revision TEXT,
    edit_revision TEXT NOT NULL CHECK (edit_revision <> ''),
    UNIQUE (settings_id, provider, id),
    CHECK ((legacy = 1 AND credential_ciphertext IS NULL AND credential_revision IS NULL)
        OR (credential_ciphertext IS NOT NULL AND credential_ciphertext <> ''
            AND credential_revision IS NOT NULL AND credential_revision <> ''))
);

CREATE UNIQUE INDEX provider_traffic_accounts_legacy
    ON provider_traffic_accounts (settings_id, provider) WHERE legacy = 1;

CREATE TABLE provider_traffic_hosts (
    id TEXT PRIMARY KEY NOT NULL CHECK (id <> ''),
    settings_id INTEGER NOT NULL DEFAULT 1 REFERENCES provider_traffic_settings(id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK (provider GLOB '[a-z0-9]*' AND provider NOT GLOB '*[^a-z0-9-]*'),
    instance_id TEXT NOT NULL CHECK (instance_id <> ''),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    half_remaining INTEGER NOT NULL DEFAULT 0 CHECK (half_remaining IN (0, 1)),
    account_id TEXT,
    credential_ciphertext TEXT,
    revision TEXT NOT NULL CHECK (revision <> ''),
    edit_revision TEXT NOT NULL CHECK (edit_revision <> ''),
    UNIQUE (provider, instance_id),
    FOREIGN KEY (settings_id, provider, account_id)
        REFERENCES provider_traffic_accounts (settings_id, provider, id),
    CHECK ((account_id IS NOT NULL AND credential_ciphertext IS NULL)
        OR (account_id IS NULL AND credential_ciphertext IS NOT NULL AND credential_ciphertext <> ''))
);

CREATE INDEX provider_traffic_hosts_account
    ON provider_traffic_hosts (account_id, settings_id, provider) WHERE account_id IS NOT NULL;

CREATE TABLE provider_traffic_latest (
    host_id TEXT PRIMARY KEY NOT NULL REFERENCES provider_traffic_hosts(id) ON DELETE CASCADE,
    binding_revision TEXT NOT NULL CHECK (binding_revision <> ''),
    attempted_at TIMESTAMP NOT NULL,
    error_category TEXT CHECK (error_category IS NULL OR error_category <> ''),
    sampled_at TIMESTAMP,
    remaining REAL,
    used REAL,
    total REAL,
    unit TEXT,
    CHECK (error_category IS NOT NULL OR sampled_at IS NOT NULL),
    CHECK ((sampled_at IS NULL AND remaining IS NULL AND used IS NULL AND total IS NULL AND unit IS NULL)
        OR (sampled_at IS NOT NULL AND remaining IS NOT NULL AND unit IS NOT NULL AND unit <> ''))
);

-- 换绑或人工换证推进绑定修订，清除旧快照。只改名称、开关或折半时保留快照。
CREATE TRIGGER provider_traffic_clear_latest_on_rebind
AFTER UPDATE OF revision ON provider_traffic_hosts
WHEN OLD.revision <> NEW.revision
BEGIN
    DELETE FROM provider_traffic_latest WHERE host_id = OLD.id;
END;

INSERT INTO provider_traffic_settings (id, enabled, home_enabled)
SELECT id, enabled, enabled FROM provider_traffic_settings_v3;

INSERT INTO provider_traffic_accounts
    (id, settings_id, provider, name, legacy, credential_ciphertext, credential_revision, edit_revision)
SELECT 'vps-legacy', s.id, 'vps', 'V.PS', 1, s.vps_credential_ciphertext,
    s.vps_revision, COALESCE(s.vps_revision, lower(hex(randomblob(16))))
FROM provider_traffic_settings_v3 s
WHERE s.vps_credential_ciphertext IS NOT NULL OR EXISTS (
    SELECT 1 FROM provider_traffic_hosts_v3 h WHERE h.settings_id = s.id AND h.provider = 'vps'
);

INSERT INTO provider_traffic_hosts
    (id, settings_id, provider, instance_id, name, enabled, half_remaining,
     account_id, credential_ciphertext, revision, edit_revision)
SELECT id, settings_id, provider, instance_id, name, enabled, half_remaining,
    CASE WHEN provider = 'vps' THEN 'vps-legacy' END, credential_ciphertext, revision, edit_revision
FROM provider_traffic_hosts_v3 ORDER BY rowid;

DROP TABLE provider_traffic_hosts_v3;
DROP TABLE provider_traffic_settings_v3;
