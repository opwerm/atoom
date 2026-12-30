package fs

// SetStep makes d call f at each step of an upload in pieces, where a test ends the process.
func SetStep(d *Driver, f func(step string)) { d.at = f }
