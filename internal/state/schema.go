package state

var migrations = map[int][]string{
	1: {
		`CREATE TABLE settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE vgs (
			name TEXT PRIMARY KEY,
			uuid TEXT NOT NULL UNIQUE,
			state TEXT NOT NULL,
			registered_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE volumes (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			resource_uuid TEXT NOT NULL UNIQUE,
			lv_name TEXT NOT NULL,
			vg_name TEXT NOT NULL REFERENCES vgs(name) ON DELETE RESTRICT,
			requested_size_bytes INTEGER NOT NULL,
			actual_size_bytes INTEGER,
			state TEXT NOT NULL,
			drift_reasons TEXT,
			last_operation_id TEXT,
			error_code TEXT,
			legacy_identity TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			UNIQUE(vg_name, lv_name)
		)`,
		`CREATE TABLE volume_tombstones (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			resource_uuid TEXT NOT NULL,
			lv_name TEXT NOT NULL,
			vg_name TEXT NOT NULL,
			size_bytes INTEGER NOT NULL,
			deleted_at TEXT NOT NULL,
			last_operation_id TEXT,
			reason TEXT,
			PRIMARY KEY (owner, volume_id, resource_uuid)
		)`,
		`CREATE TABLE volume_observations (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			lv_present INTEGER NOT NULL,
			observed_size_bytes INTEGER,
			device_path TEXT,
			observed_at TEXT NOT NULL,
			source TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE exports (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			protocol TEXT NOT NULL,
			initiator TEXT NOT NULL,
			target_name TEXT NOT NULL,
			lun INTEGER,
			nsid INTEGER,
			portal TEXT NOT NULL,
			state TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE export_observations (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			target_present INTEGER NOT NULL,
			namespace_present INTEGER NOT NULL,
			acl_present INTEGER NOT NULL,
			active_sessions INTEGER NOT NULL,
			session_state TEXT NOT NULL,
			observed_initiator TEXT,
			observed_at TEXT NOT NULL,
			source TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE grants (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			node_id TEXT NOT NULL,
			node_caller_id TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id, node_id),
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`CREATE TABLE credentials (
			id TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			protocol TEXT NOT NULL,
			secret_ciphertext BLOB NOT NULL,
			nonce BLOB NOT NULL,
			key_id TEXT NOT NULL,
			key_fingerprint TEXT NOT NULL,
			state TEXT NOT NULL,
			created_at TEXT NOT NULL,
			rotated_at TEXT,
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`CREATE UNIQUE INDEX credentials_active
			ON credentials(owner, volume_id) WHERE state = 'active'`,
		`CREATE TABLE operations (
			id TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			resource_uuid TEXT NOT NULL,
			action TEXT NOT NULL,
			request_id TEXT,
			request_hash TEXT NOT NULL,
			intent_json TEXT NOT NULL,
			state TEXT NOT NULL,
			attempt INTEGER NOT NULL,
			max_attempts INTEGER NOT NULL,
			deadline_at TEXT NOT NULL,
			last_error_code TEXT,
			last_error_retryable INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			UNIQUE(owner, volume_id, action, request_hash)
		)`,
		`CREATE TABLE audit (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp TEXT NOT NULL,
			caller TEXT NOT NULL,
			operation_id TEXT NOT NULL,
			request_id TEXT,
			volume_id TEXT,
			action TEXT NOT NULL,
			protocol TEXT,
			initiator TEXT,
			pre_state TEXT,
			post_state TEXT,
			result TEXT NOT NULL,
			error_code TEXT,
			source_ip TEXT
		)`,
		`CREATE INDEX volumes_by_owner_state ON volumes(owner, state)`,
		`CREATE INDEX operations_by_state ON operations(state)`,
		`CREATE INDEX operations_by_volume ON operations(owner, volume_id, created_at)`,
		`CREATE INDEX grants_by_expiry ON grants(expires_at)`,
		`CREATE INDEX audit_by_timestamp ON audit(timestamp)`,
	},
	2: {
		`ALTER TABLE audit ADD COLUMN resource_type TEXT`,
		`ALTER TABLE audit ADD COLUMN resource_id TEXT`,
		`ALTER TABLE audit ADD COLUMN role TEXT`,
		`ALTER TABLE audit ADD COLUMN name TEXT`,
		`ALTER TABLE audit ADD COLUMN detail TEXT`,
		`CREATE TABLE certificates (
			serial_number TEXT PRIMARY KEY,
			role TEXT NOT NULL,
			name TEXT NOT NULL,
			issued_by TEXT NOT NULL,
			issuer_serial TEXT NOT NULL,
			request_id TEXT,
			certificate_pem TEXT NOT NULL,
			client_ca_pem TEXT NOT NULL,
			cert_file TEXT NOT NULL DEFAULT '',
			key_file TEXT NOT NULL DEFAULT '',
			not_before TEXT NOT NULL,
			not_after TEXT NOT NULL,
			created_at TEXT NOT NULL,
			revoked_at TEXT,
			revoked_reason TEXT
		)`,
		`CREATE INDEX certificates_by_not_after ON certificates(not_after)`,
		`CREATE INDEX certificates_by_revoked_at ON certificates(revoked_at)`,
	},
	3: {
		`ALTER TABLE volumes RENAME TO volumes_v2`,
		`CREATE TABLE volumes (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			resource_uuid TEXT NOT NULL UNIQUE,
			lv_name TEXT NOT NULL,
			vg_name TEXT NOT NULL REFERENCES vgs(name) ON DELETE RESTRICT,
			requested_size_bytes BIGINT NOT NULL,
			actual_size_bytes BIGINT,
			state TEXT NOT NULL,
			drift_reasons TEXT,
			last_operation_id TEXT,
			error_code TEXT,
			legacy_identity TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			UNIQUE(vg_name, lv_name)
		)`,
		`INSERT INTO volumes (
			owner, volume_id, resource_uuid, lv_name, vg_name,
			requested_size_bytes, actual_size_bytes, state, drift_reasons,
			last_operation_id, error_code, legacy_identity, created_at, updated_at
		) SELECT
			owner, volume_id, resource_uuid, lv_name, vg_name,
			requested_size_bytes, actual_size_bytes, state, drift_reasons,
			last_operation_id, error_code, legacy_identity, created_at, updated_at
		FROM volumes_v2`,
		`DROP TABLE volumes_v2`,
		`CREATE INDEX volumes_by_owner_state ON volumes(owner, state)`,
		`ALTER TABLE volume_tombstones RENAME TO volume_tombstones_v2`,
		`CREATE TABLE volume_tombstones (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			resource_uuid TEXT NOT NULL,
			lv_name TEXT NOT NULL,
			vg_name TEXT NOT NULL,
			size_bytes BIGINT NOT NULL,
			deleted_at TEXT NOT NULL,
			last_operation_id TEXT,
			reason TEXT,
			PRIMARY KEY (owner, volume_id, resource_uuid)
		)`,
		`INSERT INTO volume_tombstones (
			owner, volume_id, resource_uuid, lv_name, vg_name,
			size_bytes, deleted_at, last_operation_id, reason
		) SELECT
			owner, volume_id, resource_uuid, lv_name, vg_name,
			size_bytes, deleted_at, last_operation_id, reason
		FROM volume_tombstones_v2`,
		`DROP TABLE volume_tombstones_v2`,
		`ALTER TABLE volume_observations RENAME TO volume_observations_v2`,
		`CREATE TABLE volume_observations (
			owner TEXT NOT NULL,
			volume_id TEXT NOT NULL,
			lv_present INTEGER NOT NULL,
			observed_size_bytes BIGINT,
			device_path TEXT,
			observed_at TEXT NOT NULL,
			source TEXT NOT NULL,
			PRIMARY KEY (owner, volume_id),
			FOREIGN KEY (owner, volume_id) REFERENCES volumes(owner, volume_id) ON DELETE CASCADE
		)`,
		`INSERT INTO volume_observations (
			owner, volume_id, lv_present, observed_size_bytes, device_path,
			observed_at, source
		) SELECT
			owner, volume_id, lv_present, observed_size_bytes, device_path,
			observed_at, source
		FROM volume_observations_v2`,
		`DROP TABLE volume_observations_v2`,
	},
}
