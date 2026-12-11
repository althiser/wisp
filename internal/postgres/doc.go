// Package postgres runs NextServer's managed PostgreSQL server and the
// sites' databases (SPEC section 9, docs/api.md section 10).
//
// [Manager] owns one server. [Manager.Enable] checks the data folder and
// port, saves them and starts a session in the background: the pinned
// build from package tools (download and SHA-256 check), the Visual C++
// runtime check ([MissingRuntime], plus "postgres --version" failing with
// STATUS_DLL_NOT_FOUND), initdb when the folder is empty (scram-sha-256,
// UTF-8, C locale, localhost only, a generated superuser password sealed
// with package secrets and handed to initdb in a short-lived file in the
// server account's own temp folder), then supervision. [Manager.Disable],
// [Manager.Restart] and [Manager.Move] are the other operations;
// [Manager.Start] resumes an enabled server at boot and [Manager.Close]
// stops it at shutdown. Every state change is a [Event].
//
// Supervision follows spike S2: before each start, leftover postgres.exe
// processes of this build are ended and a stale postmaster.pid removed;
// postgres.exe is started directly through the [Host]'s runner; readiness
// is confirmed here (postmaster.pid names the process and says ready,
// pg_isready answers, the superuser signs in); stopping is pg_ctl stop -m
// fast, then -m immediate, then the job. A crash restarts with backoff;
// five failures in two minutes leave it crashed.
//
// [Host] is who the server runs as: in console mode this process (the
// runner is proc.Direct), in service mode the NextServer-postgres worker
// service (a worker.Runner whose launcher is svc.PostgresLauncher, with
// Prepare granting that account its folders). initdb, postgres and pg_ctl
// always run through the Host; psql and pg_isready are clients and run as
// this process through a [Client].
//
// Databases: [Manager.CreateDatabase] maps the site name to a database and
// role name with [DatabaseName] (a strict allow-list), creates the role
// with a SCRAM-SHA-256 verifier computed here (the password itself never
// reaches the server or a command line), the database, and connect rights
// for that role only, seals the password and sets the site's variable to
// [ConnectionURL] through [SiteEnv]. SQL always goes to psql on standard
// input; names are checked and quoted ([quoteIdent], [quoteLiteral]).
// [Manager.DropDatabase] needs the database name as confirmation. A
// database whose site was deleted is kept and reattached by the next site
// of that name. Size and connections are measured with one query about
// once a minute.
package postgres
