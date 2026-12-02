package state

// RecoverableTargetDrift reports whether the recorded mismatch can be
// repaired by recreating the target from SQLite without an administrator
// decision. A missing target or ACL is recoverable; a missing LV, a size
// mismatch, an initiator mismatch, or an unattributed session is not.
//
// namespace_absent is accepted only as a consequence of a missing target or
// ACL, so an NVMe export with no target can be rebuilt without treating an
// isolated namespace change as safe to repair.
func RecoverableTargetDrift(reasons []string) bool {
	if len(reasons) == 0 {
		return false
	}
	targetOrACL := false
	for _, reason := range reasons {
		switch reason {
		case "target_absent", "acl_absent":
			targetOrACL = true
		case "namespace_absent":
			// Recoverable only when the target or ACL is also missing.
		default:
			return false
		}
	}
	return targetOrACL
}
