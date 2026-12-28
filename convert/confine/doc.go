// Package confine holds what the drivers of the convert port that read hostile files share: a child process of its own for each
// file, with limits, Landlock and seccomp, a wall time and a bound on what it says (record 0068, "Isolation"). It reads nothing of a
// file. Everything but this page runs on Linux.
package confine
