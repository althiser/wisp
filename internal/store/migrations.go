package store

// migrations are applied in order; migrations[i] brings the schema to
// version i+1. Never edit or reorder a released migration: append a new one.
var migrations = []string{
	// 1: initial schema.
	`
CREATE TABLE settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE sites (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	name               TEXT NOT NULL UNIQUE,
	type               TEXT NOT NULL CHECK (type IN ('nextjs','node','static')),
	source_kind        TEXT NOT NULL CHECK (source_kind IN ('github','git','local')),
	source_location    TEXT NOT NULL,
	source_branch      TEXT NOT NULL DEFAULT '',
	root_dir           TEXT NOT NULL DEFAULT '',
	install_cmd        TEXT NOT NULL DEFAULT '',
	build_cmd          TEXT NOT NULL DEFAULT '',
	start_cmd          TEXT NOT NULL DEFAULT '',
	release_cmd        TEXT NOT NULL DEFAULT '',
	output_dir         TEXT NOT NULL DEFAULT '',
	node_version       TEXT NOT NULL DEFAULT '',
	health_path        TEXT NOT NULL DEFAULT '/',
	port_base          INTEGER NOT NULL,
	port_count         INTEGER NOT NULL CHECK (port_count > 0),
	auto_deploy        INTEGER NOT NULL DEFAULT 0,
	enabled            INTEGER NOT NULL DEFAULT 1,
	desired_state      TEXT NOT NULL DEFAULT 'stopped' CHECK (desired_state IN ('running','stopped')),
	current_release_id INTEGER,
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL
);
CREATE INDEX sites_port_base ON sites(port_base);

CREATE TABLE domains (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id    INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	hostname   TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL
);
CREATE INDEX domains_site ON domains(site_id);

CREATE TABLE env_vars (
	site_id    INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	key        TEXT NOT NULL,
	ciphertext BLOB NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (site_id, key)
);

CREATE TABLE releases (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id         INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	ref             TEXT NOT NULL,
	folder          TEXT NOT NULL,
	node_version    TEXT NOT NULL DEFAULT '',
	package_manager TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL,
	created_at      INTEGER NOT NULL,
	activated_at    INTEGER
);
CREATE INDEX releases_site ON releases(site_id, id);

CREATE TABLE deploys (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id     INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	release_id  INTEGER REFERENCES releases(id) ON DELETE SET NULL,
	trigger     TEXT NOT NULL,
	status      TEXT NOT NULL,
	step        TEXT NOT NULL DEFAULT '',
	commit_sha  TEXT NOT NULL DEFAULT '',
	error       TEXT NOT NULL DEFAULT '',
	log_path    TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL,
	started_at  INTEGER,
	finished_at INTEGER
);
CREATE INDEX deploys_site ON deploys(site_id, id);
CREATE INDEX deploys_status ON deploys(status);

CREATE TABLE events (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id    INTEGER REFERENCES sites(id) ON DELETE SET NULL,
	level      TEXT NOT NULL,
	kind       TEXT NOT NULL,
	message    TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX events_site ON events(site_id, id);
CREATE INDEX events_created ON events(created_at);
`,
	// 2: engine metadata (M2a). The meta columns hold JSON owned by packages
	// engine and deploy (pending changes, deploy steps, commit details);
	// deploys.number is the per-site deploy number shown as "#12".
	`
ALTER TABLE sites ADD COLUMN meta TEXT NOT NULL DEFAULT '';
ALTER TABLE releases ADD COLUMN meta TEXT NOT NULL DEFAULT '';
ALTER TABLE deploys ADD COLUMN number INTEGER NOT NULL DEFAULT 0;
ALTER TABLE deploys ADD COLUMN meta TEXT NOT NULL DEFAULT '';
CREATE INDEX deploys_site_number ON deploys(site_id, number);
`,
	// 3: workspace sites (the site's root folder is an app of a pnpm or npm
	// workspace; install and build run at the source top).
	`ALTER TABLE sites ADD COLUMN workspace INTEGER NOT NULL DEFAULT 0;`,
	// 4: managed PostgreSQL databases (SPEC section 9). A database outlives
	// a deleted site unless it is dropped: site_id becomes NULL and a later
	// site of the same name reattaches it. name is the database and role
	// name; password is sealed with the secrets box.
	`
CREATE TABLE databases (
	name       TEXT PRIMARY KEY,
	site_id    INTEGER UNIQUE REFERENCES sites(id) ON DELETE SET NULL,
	env_key    TEXT NOT NULL,
	password   BLOB NOT NULL,
	created_at INTEGER NOT NULL
);
`,
	// 5: background processes (a site's processes besides the website):
	// a JSON array of {name, dir, command}; '' for none.
	`ALTER TABLE sites ADD COLUMN background TEXT NOT NULL DEFAULT '';`,
	// 6: database backups (SPEC section 9). databases.backup holds the
	// database's own backup settings as JSON owned by package backup ('' =
	// the global defaults). backup_runs is the history of backups and
	// restores; database is a name, not a reference, so the history stays
	// readable after a drop.
	`
ALTER TABLE databases ADD COLUMN backup TEXT NOT NULL DEFAULT '';
CREATE TABLE backup_runs (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	database    TEXT NOT NULL,
	kind        TEXT NOT NULL,
	status      TEXT NOT NULL,
	file        TEXT NOT NULL DEFAULT '',
	destination TEXT NOT NULL DEFAULT '',
	size_bytes  INTEGER NOT NULL DEFAULT 0,
	sha256      TEXT NOT NULL DEFAULT '',
	error_code  TEXT NOT NULL DEFAULT '',
	error       TEXT NOT NULL DEFAULT '',
	meta        TEXT NOT NULL DEFAULT '',
	started_at  INTEGER NOT NULL,
	finished_at INTEGER
);
CREATE INDEX backup_runs_database ON backup_runs(database, id);
`,
	// 7: "Copy every file on each deploy" (local-folder sites): no file is
	// shared with the previous release (SPEC section 7).
	`ALTER TABLE sites ADD COLUMN copy_all_files INTEGER NOT NULL DEFAULT 0;`,
	// 8: build with Node's legacy OpenSSL provider (older webpack builds;
	// SPEC section 7, "Older build tools").
	`ALTER TABLE sites ADD COLUMN legacy_openssl INTEGER NOT NULL DEFAULT 0;`,
	// 9: per-site Redis servers (SPEC section 9a). One row per site that
	// turned Redis on; it goes with the site. port is unique across sites;
	// password is sealed with the secrets box; max_memory is maxmemory in
	// bytes; enabled is 0 while Redis is turned off with its data kept.
	`
CREATE TABLE site_redis (
	site_id    INTEGER PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
	port       INTEGER NOT NULL UNIQUE,
	password   BLOB NOT NULL,
	max_memory INTEGER NOT NULL,
	enabled    INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL
);
`,
	// 10: whole-site backups (SPEC section 9, "Backups"). sites.backup holds
	// the site's own backup settings (JSON owned by package backup); the
	// settings a database had move to the site that owns it. backup_runs.site
	// names the site a run belongs to; earlier runs of a database that
	// belongs to a site are given that site, so its history and schedule
	// carry over. A database kept after its site was deleted keeps its
	// settings column unused (it was never scheduled).
	`
ALTER TABLE sites ADD COLUMN backup TEXT NOT NULL DEFAULT '';
UPDATE sites SET backup = COALESCE((SELECT d.backup FROM databases d WHERE d.site_id = sites.id), '');
ALTER TABLE backup_runs ADD COLUMN site TEXT NOT NULL DEFAULT '';
UPDATE backup_runs SET site = COALESCE((SELECT s.name FROM databases d JOIN sites s ON s.id = d.site_id WHERE d.name = backup_runs.database), '');
CREATE INDEX backup_runs_site ON backup_runs(site, id);
`,
	// 11: start a Next.js site from its standalone build (SPEC section 7,
	// "Next.js specifics"); off by default.
	`ALTER TABLE sites ADD COLUMN standalone INTEGER NOT NULL DEFAULT 0;`,
	// 12: imports from Docker (SPEC section 14). One row per import of a
	// compose project, kept until "Done with Docker" or "Remove this
	// import". The engine owns the state machine and the JSON columns: plan
	// (the reviewed dockerimport.Plan, which holds no secret), choices (the
	// user's answers on the review screen), progress (step results) and
	// switch (what Switch over changed in Docker and DNS, so Switch back
	// can undo it: container IDs with their original restart policies, DNS
	// records with their original targets). No setting value or password is
	// ever stored here. site is the site's name, not a reference: the row
	// outlives a site deleted while Docker containers are still stopped.
	`
CREATE TABLE imports (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	project    TEXT NOT NULL,
	site       TEXT NOT NULL,
	state      TEXT NOT NULL,
	step       TEXT NOT NULL DEFAULT '',
	plan       TEXT NOT NULL,
	choices    TEXT NOT NULL DEFAULT '',
	progress   TEXT NOT NULL DEFAULT '',
	switch     TEXT NOT NULL DEFAULT '',
	error_code TEXT NOT NULL DEFAULT '',
	error      TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX imports_site ON imports(site);
`,
	// 13: the folder a site's release command runs in ('' = automatic,
	// '.' = the top folder; SPEC section 7, "Release command"), and the tag
	// pattern a GitHub site follows instead of its branch ('' = follow the
	// branch; SPEC section 7, "Triggers").
	`
ALTER TABLE sites ADD COLUMN release_dir TEXT NOT NULL DEFAULT '';
ALTER TABLE sites ADD COLUMN tag_pattern TEXT NOT NULL DEFAULT '';
`,
	// 14: HTTPS on this server (SPEC section 17). https_domains holds each
	// site domain's certificate source ('store', 'file' or 'acme'; no row is
	// 'none'); config is JSON owned by package https (the store
	// certificate's thumbprint, subject and issuer, Follow renewals); file
	// is an uploaded certificate and key sealed with the secrets box.
	// https_sites holds the per-site "Redirect HTTP to HTTPS" switch (no
	// row: on). Both go with their site.
	`
CREATE TABLE https_domains (
	hostname   TEXT PRIMARY KEY,
	site_id    INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	source     TEXT NOT NULL CHECK (source IN ('store','file','acme')),
	config     TEXT NOT NULL DEFAULT '',
	file       BLOB,
	updated_at INTEGER NOT NULL
);
CREATE INDEX https_domains_site ON https_domains(site_id);
CREATE TABLE https_sites (
	site_id  INTEGER PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
	redirect INTEGER NOT NULL DEFAULT 1
);
`,
	// 15: imports from IIS (SPEC section 18) share the imports table. kind
	// is 'docker' (project is the compose project) or 'iis' (project is
	// the IIS site's name; plan is an iisimport.Plan and switch records the
	// PM2 app, the IIS site's serverAutoStart and state, and the HTTPS
	// settings Switch over changed).
	`ALTER TABLE imports ADD COLUMN kind TEXT NOT NULL DEFAULT 'docker';`,
	// 16: what an app needs (SPEC section 21). One row per requirement found
	// in a site's code (re-read on each deploy); data is JSON owned by
	// package requirements. not_needed is the user's acknowledgement
	// (kept while the requirement is still found); path is the folder a
	// found program is in, which the site's processes get on their PATH.
	`
CREATE TABLE site_requirements (
	site_id    INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	id         TEXT NOT NULL,
	data       TEXT NOT NULL,
	not_needed INTEGER NOT NULL DEFAULT 0,
	path       TEXT NOT NULL DEFAULT '',
	found_at   INTEGER NOT NULL,
	seen_at    INTEGER NOT NULL,
	PRIMARY KEY (site_id, id)
);
`,
	// 17: several PostgreSQL versions and extension packs (SPEC section
	// 22). pg_servers holds one row per installed major version; the single
	// server of earlier builds (the "postgres" setting, always major 18)
	// becomes the default server, keeping its data folder, port, service
	// (WISP-postgres) and superuser password setting. preload is the
	// server's shared_preload_libraries (comma-separated). databases.server
	// is the major version a database lives on (0 = the default server);
	// databases.packs is a JSON array of the extension packs installed in it.
	// pg_server_packs records the packs whose files are in a server's build.
	// pg_old_databases are databases left on their old server by "Move to
	// version", kept until the user deletes them.
	`
CREATE TABLE pg_servers (
	major      INTEGER PRIMARY KEY,
	is_default INTEGER NOT NULL DEFAULT 0,
	enabled    INTEGER NOT NULL DEFAULT 0,
	data_dir   TEXT NOT NULL DEFAULT '',
	port       INTEGER NOT NULL DEFAULT 0,
	preload    TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
INSERT INTO pg_servers(major, is_default, enabled, data_dir, port, created_at)
	SELECT 18, 1,
		CASE WHEN json_extract(value, '$.enabled') THEN 1 ELSE 0 END,
		COALESCE(json_extract(value, '$.dataDir'), ''),
		COALESCE(json_extract(value, '$.port'), 0),
		updated_at
	FROM settings WHERE key = 'postgres' AND json_valid(value);
ALTER TABLE databases ADD COLUMN server INTEGER NOT NULL DEFAULT 0;
UPDATE databases SET server = 18;
ALTER TABLE databases ADD COLUMN packs TEXT NOT NULL DEFAULT '';
CREATE TABLE pg_server_packs (
	server       INTEGER NOT NULL,
	pack         TEXT NOT NULL,
	installed_at INTEGER NOT NULL,
	PRIMARY KEY (server, pack)
);
CREATE TABLE pg_old_databases (
	server   INTEGER NOT NULL,
	name     TEXT NOT NULL,
	moved_to INTEGER NOT NULL,
	site     TEXT NOT NULL DEFAULT '',
	moved_at INTEGER NOT NULL,
	PRIMARY KEY (server, name)
);
`,
	// 18: how a site is shown in the list. display_name is a friendly name
	// (the site's name stays its identity: service, folders, .localhost
	// address); group_name puts sites under one heading ("" = ungrouped).
	`
CREATE TABLE site_labels (
	site_id      INTEGER PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
	display_name TEXT NOT NULL DEFAULT '',
	group_name   TEXT NOT NULL DEFAULT ''
);
`,
	// 19: per-site redirects and local-port proxy rules managed in the UI.
	// host is optional ("" = any domain of the site); from_path is a path
	// or pattern ("/discord", "/*"); to_url is the destination URL or path;
	// status is 301, 302, 307, 308 or 200 (reverse proxy / rewrite).
	`
CREATE TABLE site_redirects (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	site_id    INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	ord        INTEGER NOT NULL DEFAULT 0,
	host       TEXT NOT NULL DEFAULT '',
	from_path  TEXT NOT NULL,
	to_url     TEXT NOT NULL,
	status     INTEGER NOT NULL DEFAULT 302,
	created_at INTEGER NOT NULL
);
CREATE INDEX site_redirects_site ON site_redirects(site_id, ord, id);
`,
	// 20: a static site from a local folder with no build command can be
	// served live from that folder instead of a copied release (SPEC
	// section 7, "Live folder").
	`ALTER TABLE sites ADD COLUMN live_folder INTEGER NOT NULL DEFAULT 0;`,
	// 21: previous PostgreSQL addresses follow their site's ID and are
	// removed with the site. Earlier ciphertext used the site name as
	// associated data. Keep it only when the setting was written strictly
	// after the current site was created. Ties could belong to a reused name.
	`
CREATE TABLE site_previous_database_addresses (
	site_id          INTEGER PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
	ciphertext       BLOB NOT NULL,
	legacy_site_name TEXT NOT NULL DEFAULT ''
);
INSERT INTO site_previous_database_addresses(site_id, ciphertext, legacy_site_name)
	SELECT s.id, CAST(p.value AS BLOB), s.name
	FROM sites s JOIN settings p ON p.key = 'site.prev_db.' || s.name
	WHERE p.updated_at > s.created_at;
DELETE FROM settings WHERE key GLOB 'site.prev_db.*';
`,
}
