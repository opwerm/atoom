#!/usr/bin/env python3
# Lists what an .rpm package holds, from its header, with the standard library only: check-package.sh runs in jobs that have no rpm.
#
#   rpm-contents.py FILE                  one line per path, "- path" (a file), "d path" (a directory), "l path" (a link), "? path",
#                                         then one line per scriptlet, "s NAME"
#   rpm-contents.py FILE --script NAME    the text of that scriptlet
import struct
import sys

# The tags of a header that run something on the host, by name.
SCRIPTS = {
    1023: "PREIN", 1024: "POSTIN", 1025: "PREUN", 1026: "POSTUN", 1065: "TRIGGERSCRIPTS", 1079: "VERIFYSCRIPT",
    1151: "PRETRANS", 1152: "POSTTRANS", 5066: "FILETRIGGERSCRIPTS", 5076: "TRANSFILETRIGGERSCRIPTS",
    5101: "PREUNTRANS", 5102: "POSTUNTRANS",
}
DIRINDEXES, BASENAMES, DIRNAMES, FILEMODES, OLDFILENAMES = 1116, 1117, 1118, 1030, 1027


def header(data, at):
    """The tags of the header that begins at `at`, and where it ends."""
    if data[at:at + 4] != b"\x8e\xad\xe8\x01":
        raise ValueError("no rpm header at %d" % at)
    count, size = struct.unpack_from(">II", data, at + 8)
    index, store = at + 16, at + 16 + 16 * count
    end = store + size
    if end > len(data):
        raise ValueError("a header past the end of the file")
    tags = {}
    for i in range(count):
        tag, kind, offset, n = struct.unpack_from(">IIII", data, index + 16 * i)
        p = store + offset
        if kind == 3:
            tags[tag] = list(struct.unpack_from(">%dH" % n, data, p))
        elif kind == 4:
            tags[tag] = list(struct.unpack_from(">%dI" % n, data, p))
        elif kind in (6, 8, 9):
            values = []
            for _ in range(1 if kind == 6 else n):
                z = data.index(b"\0", p, end)
                values.append(data[p:z].decode("utf-8"))
                p = z + 1
            tags[tag] = values
        else:
            tags[tag] = []
    return tags, end


def read(path):
    with open(path, "rb") as f:
        data = f.read()
    if data[:4] != b"\xed\xab\xee\xdb":
        raise ValueError("not an rpm")
    _, end = header(data, 96)  # the signature, padded to eight bytes
    tags, _ = header(data, (end + 7) // 8 * 8)
    return tags


def main():
    tags = read(sys.argv[1])
    if len(sys.argv) == 4 and sys.argv[2] == "--script":
        wanted = next(t for t, n in SCRIPTS.items() if n == sys.argv[3])
        sys.stdout.write("\n".join(tags.get(wanted, [])))
        return
    if len(sys.argv) != 2:
        raise ValueError("usage: rpm-contents.py FILE [--script NAME]")
    paths = [tags[DIRNAMES][d] + b for d, b in zip(tags.get(DIRINDEXES, []), tags.get(BASENAMES, []))]
    paths = paths or tags.get(OLDFILENAMES, [])
    for path, mode in zip(paths, tags.get(FILEMODES, []), strict=True):
        print({0o100000: "-", 0o040000: "d", 0o120000: "l"}.get(mode & 0o170000, "?"), path)
    for tag, name in sorted(SCRIPTS.items()):
        if tag in tags:
            print("s", name)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, StopIteration, struct.error, OSError) as e:
        sys.exit("rpm-contents: %s: %s" % (sys.argv[1] if len(sys.argv) > 1 else "", e))
