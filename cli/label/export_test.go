package label

// MachineKeyLint and PrepareError expose the classifiers to label_test.
var (
	MachineKeyLint = machineKeyLint
	PrepareError   = prepareError
)

// LegacyUncarried is the warning Read gives for legacy content no accessor
// returns.
const LegacyUncarried = legacyUncarried

// StampConflict exposes the conflicting-families classifier to label_test.
var StampConflict = stampConflict
