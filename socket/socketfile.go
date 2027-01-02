package socket

import "os"

// socketFile is the file of a UNIX socket that a server made, kept so that the server removes that file and no other.
type socketFile struct {
	path string
	made os.FileInfo // its Lstat as it was made
}

// remove removes the file at the path when it is still the one the server made. Another file there, such as the socket of a server
// that took the path over while this one was stopping, and no file at all, are left as they are.
//
// Device and inode alone do not tell the two apart. The old server closes its listener at the start of its stop, and from then on
// nothing of it holds the inode once its connections are closed too: ext4 then gives the number to the next file made, which is the
// new server's socket. So the modification time has to be the same as well. It is set when the file is made, and a rename, a chmod
// and a chown leave it.
//
// A file put there between the look and the removal is not seen: the system has no removal of "this file only".
func (f socketFile) remove() {
	now, err := os.Lstat(f.path)
	if err == nil && os.SameFile(f.made, now) && now.ModTime().Equal(f.made.ModTime()) {
		_ = os.Remove(f.path)
	}
}
