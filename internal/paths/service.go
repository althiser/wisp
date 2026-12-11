package paths

// PendingProfiles lists Windows profiles of deleted site accounts whose
// removal is still being retried (service mode, package svc).
func (l Layout) PendingProfiles() string { return l.join("data", "pending-profiles.json") }

// SelftestReport is where the service's self-test writes its report.
func (l Layout) SelftestReport() string { return l.join("logs", "selftest.txt") }
