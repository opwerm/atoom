// Package names is what the block takes for the names in the keys of its items: the block checks its options and requests with it, and
// the file of the wraps its lines.
package names

import "regexp"

var (
	// Scope is the pattern of a scope that is not the installation's own.
	Scope = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	// Name is the pattern of a purpose's name; its length is checked beside it.
	Name = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	// Prefix is the pattern of the prefix of the block's keys.
	Prefix = regexp.MustCompile(`^[!-~]{0,127}/$`)
)
