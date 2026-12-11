// Package backup backs up and restores whole sites (SPEC section 9,
// "Backups"; docs/api.md section 10.3). It runs inside the main service.
//
// One file per site per run, nextserver-<site>-<UTC>.nsbackup (archive.go):
// a stored zip with the site's database dump, a Redis snapshot, its
// settings sealed with the backup password (package secrets' export
// format; password.go), its storage folder and its configuration
// (site.json, siteconfig.go), described by manifest.json with every part's
// size and SHA-256. Older per-database backups (nextserver-<db>-<UTC>.dump
// with a .json sidecar) stay listed and restorable.
//
// Settings: global defaults (schedule, destination, how many to keep;
// stored as the "backups" setting) and a per-site [Override] plus the
// storage switch (stored with the site). A [Schedule] is off, daily at a
// local time, every N hours, or weekly on chosen days; [Schedule.Next]
// does the arithmetic, including daylight-saving changes. A [Destination]
// is a local folder or a \\server\share path; mapped drive letters are
// refused, because they belong to the signed-in user's session.
//
// [Manager] owns one queue and one worker, so backups run one at a time
// overall and never twice for the same site. A site with nothing worth
// backing up is not scheduled by the defaults.
//
// A run takes the Redis snapshot and the database dump close together,
// seals the settings, reads the storage folder (links are never followed),
// writes the file in staging (data\backup-staging), checks it against its
// manifest, and only then copies it to the destination under a temporary
// name, renames it and reads it back. Only files whose name matches and
// whose manifest (or sidecar) agrees are ever listed or deleted (files.go).
//
// A restore fetches the file and checks every chosen part before touching
// the site, keeps deploys out ([Sites].BeginRestore), stops the site only
// for the parts that need it, takes a safety backup, restores each part on
// its own (a failure leaves that part as it was) and starts the site again.
// The storage folder is unpacked beside the current one and swapped in; the
// previous one is kept. A site can also be made anew from a file.
//
// Passwords (network sign-ins, the backup password) are sealed with
// package secrets; they and the settings are never returned, logged or put
// on a command line.
package backup
