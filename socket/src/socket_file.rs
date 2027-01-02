//! The file of a UNIX socket that a server made, kept so that the server removes that file and no other.

use std::os::unix::fs::MetadataExt as _;
use std::path::PathBuf;

/// Which file it is: its device and inode, and its modification time in seconds and nanoseconds.
type Identity = (u64, u64, i64, i64);

fn identity(m: &std::fs::Metadata) -> Identity {
    (m.dev(), m.ino(), m.mtime(), m.mtime_nsec())
}

/// A socket file, as it was made.
#[derive(Debug)]
pub(crate) struct SocketFile {
    path: PathBuf,
    made: Identity,
}

impl SocketFile {
    /// The file at `at` as it is now, which is going to have the name `path`: a rename changes neither the file nor its time.
    pub(crate) fn made(at: &std::path::Path, path: PathBuf) -> std::io::Result<Self> {
        let made = identity(&std::fs::symlink_metadata(at)?);
        Ok(Self { path, made })
    }

    /// Removes the file at the path when it is still the one the server made. Another file there, such as the socket of a server
    /// that took the path over, and no file at all, are left as they are.
    ///
    /// Device and inode alone do not tell the two apart. Once the old server's listener and connections are closed, nothing holds
    /// the inode of its file, and ext4 gives the number to the next file made, which is the new server's socket. So the
    /// modification time has to be the same as well. It is set when the file is made, and a rename, a chmod and a chown leave it.
    ///
    /// A file put there between the look and the removal is not seen: the system has no removal of "this file only".
    pub(crate) fn remove(&self) {
        if std::fs::symlink_metadata(&self.path).is_ok_and(|m| identity(&m) == self.made) {
            let _ = std::fs::remove_file(&self.path);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::server::listen;

    /// The same file remembered with another time stands for a later file with the same number, on every file system.
    #[tokio::test]
    async fn a_file_with_the_number_of_the_made_one_and_another_time_stays() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("s.sock");
        let (_listener, mut file) = listen(&path, 0o600, None).unwrap();
        file.made.2 -= 1;
        file.remove();
        assert!(path.exists(), "a file of another time was removed");
        file.made.2 += 1;
        file.remove();
        assert!(!path.exists(), "the file that was made stays");
    }

    /// A real later socket at the same path, after the old listener is closed and its file gone: on ext4 it has the number of the
    /// old one, and the old server's removal is still not to touch it.
    #[tokio::test]
    async fn the_old_removal_leaves_a_later_socket_at_the_path() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("s.sock");
        let (old, old_file) = listen(&path, 0o600, None).unwrap();
        let old_number = std::fs::symlink_metadata(&path).unwrap().ino();
        drop(old);
        std::fs::remove_file(&path).unwrap();
        // Past the step of the file system's clock.
        std::thread::sleep(std::time::Duration::from_millis(20));
        let (_next, next_file) = listen(&path, 0o600, None).unwrap();
        println!(
            "the later socket has the number of the old one: {}",
            std::fs::symlink_metadata(&path).unwrap().ino() == old_number
        );
        old_file.remove();
        assert!(path.exists(), "the later socket was removed");
        next_file.remove();
        assert!(!path.exists(), "its own server did not remove it");
    }
}
