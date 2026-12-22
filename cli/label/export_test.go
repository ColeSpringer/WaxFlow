package label

import "github.com/colespringer/waxflow/container"

// MachineKeyLint and PrepareError expose the classifiers to label_test.
var (
	MachineKeyLint = machineKeyLint
	PrepareError   = prepareError
)

// LegacyUncarried is the warning Read gives for legacy content no accessor
// returns.
const LegacyUncarried = legacyUncarried

// Unmeasured is the view Read gives the library of its source.
func Unmeasured(src container.Source) container.Source { return &unmeasured{Source: src} }
