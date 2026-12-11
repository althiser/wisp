// Package apitest provides an in-memory [api.Backend] that behaves
// plausibly, for the API's tests and for running the real UI against the Go
// server before the engine exists.
//
// [New] seeds five sites: shop (nextjs, github, running, with a failed
// deploy in its history), blog (static, folder, running), api (node,
// crashed), docs (nextjs, stopped, never deployed) and worker (node, with a
// deploy in progress). Deploys walk through their steps every
// Options.StepDelay, writing deploy log lines; a source whose URL or path
// contains "fail" fails at the build step. Running sites produce app log
// lines every Options.LogEvery, and stats events go out every
// Options.StatsEvery. Inspection uses hints in the path or URL: "missing",
// "submodule", "yarn", "old-lock", "static", "node", "private".
//
// [Store] is an in-memory auth.SettingsStore. TestDevServer (dev_test.go)
// serves the real UI against the fake when NEXTSERVER_DEV_ADDR is set:
//
//	NEXTSERVER_DEV_ADDR=127.0.0.1:7080 go test ./internal/api/apitest -run TestDevServer -timeout 0
//
// Exported surface: [New], [Options], [Fake] (the Backend methods plus
// Close, EmitLog, Subscribers, SetSiteState), [Store], [NewStore].
package apitest
