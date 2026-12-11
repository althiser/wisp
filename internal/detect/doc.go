// Package detect works out how to install, build and run a site from its
// source tree (SPEC section 4, "Site types" and "Runtime resolution").
//
// [Detect] reads package.json, lockfiles, .nvmrc and .env.example in an
// unpacked tree (optionally a monorepo subfolder) and returns a [Result]:
// the site [Type] (nextjs, node or static), package manager and pnpm
// version, the Node version request, the install, build and start commands,
// the static output folder, the env keys the project documents, and any
// [Problem]s. Blocking problems (no package.json, yarn or bun lockfiles,
// nothing to start or serve) stop a deploy; non-blocking ones (no lockfile,
// pnpm lockfile/packageManager mismatch, a start script that has to go
// through the package manager) are warnings. Every problem message is one
// plain sentence. Per-site [Overrides] replace detected values.
//
// Commands are display strings ("pnpm install --frozen-lockfile",
// "next start"). [PlanCommand] and [PlanStart] turn them into an
// [Invocation]: which program to run (node, pnpm, npm, npx or, as a last
// resort, cmd.exe) and its arguments. Site processes are never launched
// through a package manager when it can be avoided (SPEC section 5): "next
// start" becomes node.exe node_modules/next/dist/bin/next start, a start
// script that is a plain "node <file>" runs node directly, and anything else
// is marked [Invocation.Degraded] because the package manager wrapper
// swallows the shutdown signal.
//
// .env files are parsed by package dotenv (the one parser, docs/api.md
// section 8). [ValidateRootDir] checks a monorepo root folder.
//
// Detection only reads files; it never runs anything and never touches the
// network itself. It reads through an [FS]: the disk ([Detect]), or a
// sparse copy of a GitHub commit ([DetectFS] with package source's
// SparseFS, which fetches a file when it is read; a [Prefetcher] is told
// which files are about to be read). Resolving a Node version request to an exact build is the job of
// package tools.
package detect
