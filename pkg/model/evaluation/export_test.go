package evaluation

// SetCheckInvariantsForTesting enables checks of the invariants of
// publication order and settlement, causing violations to panic.
func SetCheckInvariantsForTesting(enabled bool) {
	checkInvariants = enabled
}
