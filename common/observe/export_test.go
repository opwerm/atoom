package observe

import "slices"

// Reasons is the closed list, for the test that holds it to the table.
func Reasons() []string { return slices.Clone(reasons) }
