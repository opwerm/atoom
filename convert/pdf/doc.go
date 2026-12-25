// Package pdf is the PDF driver of the convert port (record 0068): PDFium, run as WebAssembly by wazero, without cgo, in one child
// process for each file. The Go module is atoom.id/convert/pdf. It runs on Linux.
//
// The driver's own process parses nothing of a file but its first bytes. It starts itself again for each file; the child sets its
// limits and confines itself before it reads, and hands back the text of the pages on a pipe. So the program that uses this package
// calls [RunChild] first in its main function (the thin main cmd/pdf does).
//
// The page of the driver, with its limits and what bounds them, is README.md.
package pdf
