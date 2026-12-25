// Package nodump keeps what a program holds in memory, such as the files it works on, out of a core dump and away from other
// processes of the same user. It is the small part of atoom.id/common/harden that a program calls which holds no key: it locks no
// memory.
package nodump
