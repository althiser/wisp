// Package requirements finds what an app needs from the server it runs on
// (SPEC section 21, "What an app needs") and checks each need against this
// server.
//
// Collect reads a project's own files (migration SQL, example env files,
// lockfiles, package scripts and sources, Node version files, the
// Dockerfile and the compose file) and returns [Requirement]s with the
// evidence each came from. Nothing in a project is read for NextServer's
// sake except a compose file's x-nextserver extension.
//
// Check turns requirements into [Line]s with one state each (ready,
// provide, install, another_server, cant_run, not_needed) and at most one
// primary [Action], asking the server through small interfaces
// ([ExtensionChecker], [PackFinder], [ProgramFinder], [NodeChecker],
// [ServiceChecker]) so tests use fakes.
//
// The catalog (requirements.json, embedded) holds remedies only: winget IDs
// and vendor links for programs, the Windows equivalent of apt and apk
// packages, and the reasons some packages can't run on Windows. A
// requirement not in the catalog is still found, checked and shown.
package requirements
