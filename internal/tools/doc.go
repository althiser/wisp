// Package tools resolves and installs the portable toolchain a site needs:
// Node.js from nodejs.org and the standalone pnpm.exe from the npm registry.
// Nothing is installed system-wide; everything lands in tools/ (package
// paths) and is verified before use.
//
// Node: [Manager.ResolveNodeVersion] picks a version from the site setting,
// .nvmrc, engines.node, or the newest LTS (index.json). [Manager.EnsureNode]
// downloads node-<v>-win-x64.zip, checks it against SHASUMS256.txt, unpacks
// it into tools/.staging and renames it to tools/node/<v>/.
//
// pnpm: [DetectPackageManager] chooses pnpm or npm and the pnpm version
// (packageManager, else [DefaultPnpmVersion]). [Manager.EnsurePnpm] fetches
// the whole @pnpm/exe package and the Windows x64 binary package it names
// (@pnpm/exe.win32-x64 for pnpm 12+, @pnpm/win-x64 before), checks each
// against the registry's sha512 integrity value and assembles them in
// tools/pnpm/<v>/ (see the layout table in pnpm.go; pnpm 11's pnpm.exe
// needs @pnpm/exe's dist/ beside it). [Manager.RemovePnpm] deletes a
// version that does not run. npm itself is the copy bundled with Node
// ([NpmCLI]).
//
// Installs are idempotent and safe under concurrency: callers in one process
// share a single download, and a folder becomes visible only by an atomic
// rename that carries a marker file, so a crashed or competing install never
// leaves a half-written tool behind.
//
// Exported surface: [New], [Options], [Manager] (ResolveNodeVersion,
// EnsureNode, InstalledNode, EnsurePnpm, InstalledPnpm, RemovePnpm), [Node], [Pnpm],
// [NodeResolution], [PackageManager], [DetectPackageManager], [NpmCLI],
// [Progress], [ProgressFunc], the Phase* constants and default URLs.
package tools
