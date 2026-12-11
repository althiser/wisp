// Package webui serves the admin UI bundle (web/dist, built by Vite) from
// an embedded filesystem.
//
// The bundle is embedded from the dist folder next to this file. A tiny
// placeholder dist/index.html is checked in so the package always
// compiles; "build.ps1 -Web" builds web/ and swaps the real bundle in for
// the duration of the Go build, then restores the placeholder.
//
// Serving rules:
//   - GET and HEAD only (anything else is 405).
//   - An existing file is served with an explicit content type (the
//     Windows registry's MIME table is not trusted) and a strong ETag.
//   - Files under /assets/ (content-hashed by Vite) are cached for a year,
//     immutable. index.html and every other file are "no-cache", so a new
//     build is picked up at once while unchanged files revalidate cheaply.
//   - A missing path that looks like a file (has an extension) or is under
//     /assets/ is a 404. Any other path returns index.html (client-side
//     routing).
//   - Dotfiles are never served.
//
// Callers route /api elsewhere first; security headers (CSP and so on) are
// set by the caller too.
//
// Exported surface: [Handler], [New], [HasBundle].
package webui
