// Command standin is a child of the PDF driver for its tests alone: it compiles PDFium and reads files as the real child does, but
// a file that names a way to misbehave ("stand-in:spin") gets that instead. It sets the child's own limits first.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"atoom.id/convert/confine"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/child"
	"atoom.id/convert/pdf/internal/wire"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// sink keeps what allocate takes.
var sink [][]byte

// hosts are the hosts that the stand-in can be on, by the first argument: what the kernel there does not let a process do, as
// some container runtimes and old kernels do not.
var hosts = map[string][]uint32{
	"no-landlock": {unix.SYS_LANDLOCK_CREATE_RULESET},
	"no-seccomp":  {unix.SYS_SECCOMP},
	"neither":     {unix.SYS_LANDLOCK_CREATE_RULESET, unix.SYS_SECCOMP},
}

// without makes the kernel answer this process as one that does not have the calls: a seccomp filter on every thread.
func without(calls []uint32) error {
	filter := []unix.SockFilter{{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0}} // the number of the call
	for _, n := range calls {
		filter = append(filter,
			unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: n, Jt: 0, Jf: 1},
			unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)})
	}
	filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} //nolint:gosec // a few
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC,
		uintptr(unsafe.Pointer(&program))) //nolint:gosec // the call's argument
	if errno != 0 {
		return errno
	}
	return nil
}

// fork makes a process that leaves the process group for a session of its own, and says what worked.
func fork() []string {
	// The raw call, as a child that is taken over would make it: the new process does nothing but these two calls.
	pid, _, errno := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if errno != 0 {
		return nil
	}
	if pid == 0 {
		_, _, errno = syscall.RawSyscall(syscall.SYS_SETSID, 0, 0, 0)
		_, _, _ = syscall.RawSyscall(syscall.SYS_EXIT_GROUP, uintptr(errno), 0, 0)
	}
	var status syscall.WaitStatus
	if _, err := syscall.Wait4(int(pid), &status, 0, nil); err == nil && status.ExitStatus() == 0 { //nolint:gosec // a process number
		return []string{"forked", "left-the-group"}
	}
	return []string{"forked"}
}

// reach is what of the world outside the child could be reached.
func reach(socket, udp, file string) (found []string) {
	found = fork()
	if fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0); err == nil {
		if syscall.Connect(fd, &syscall.SockaddrUnix{Name: socket}) == nil {
			found = append(found, "connected-to-a-socket")
		}
		_ = syscall.Close(fd)
	}
	if to, err := netip.ParseAddrPort(udp); err == nil {
		if fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0); err == nil {
			if syscall.Sendto(fd, []byte("out"), 0, &syscall.SockaddrInet4{Port: int(to.Port()), Addr: to.Addr().As4()}) == nil {
				found = append(found, "sent-udp")
			}
			_ = syscall.Close(fd)
		}
	}
	if os.Chmod(file, 0o777) == nil { //nolint:gosec // the test's own file
		found = append(found, "changed-a-mode")
	}
	return append(found, beyondItsLimits()...)
}

// beyondItsLimits is what worked of the ways around the memory limit, of becoming dumpable again and of the calls of the two
// families of messages, semaphores and shared memory: none of these calls makes anything, with what they are given here.
func beyondItsLimits() (found []string) {
	for name, flags := range map[string]int{
		"shared-memory":  unix.MAP_SHARED | unix.MAP_ANONYMOUS,
		"growing-memory": unix.MAP_PRIVATE | unix.MAP_ANONYMOUS | unix.MAP_GROWSDOWN,
	} {
		if b, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, flags); err == nil {
			found = append(found, name)
			_ = unix.Munmap(b)
		}
	}
	if unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0) == nil {
		found = append(found, "became-dumpable")
	}
	for name, number := range map[string]uintptr{
		"msgrcv": unix.SYS_MSGRCV, "semtimedop": unix.SYS_SEMTIMEDOP, "shmdt": unix.SYS_SHMDT, "mq_unlink": unix.SYS_MQ_UNLINK,
		"mq_timedsend": unix.SYS_MQ_TIMEDSEND, "mq_timedreceive": unix.SYS_MQ_TIMEDRECEIVE, "mq_notify": unix.SYS_MQ_NOTIFY,
		"mq_getsetattr": unix.SYS_MQ_GETSETATTR, "fallocate": unix.SYS_FALLOCATE,
	} {
		none := ^uintptr(0) // no queue, no set, no address
		if _, _, errno := syscall.Syscall6(number, none, 0, 0, 0, 0, 0); errno != syscall.EPERM {
			found = append(found, "called-"+name)
		}
	}
	return found
}

func run(args []string) int {
	// "slow" and a path: the compiling of PDFium takes 5 s longer while there is a file at the path.
	if args[0] == "slow" {
		if _, err := os.Stat(args[1]); err == nil && args[2] == "atoom-pdf-prepare" {
			time.Sleep(5 * time.Second)
		}
		args = args[2:]
	}
	// "later", a path and a host: the children that read files are on that host while there is a file at the path.
	if args[0] == "later" {
		path, host := args[1], args[2]
		args = args[3:]
		if _, err := os.Stat(path); err == nil && args[0] == "atoom-pdf-child" {
			args = append([]string{host}, args...)
		}
	}
	// "loose": the directory of the compiled PDFium ends up with a mode that others can enter, as on a file system that does not
	// keep modes.
	if args[0] == "loose" {
		args = args[1:]
		status, _ := pdf.RunChild(args)
		if cfg, err := child.Parse(args[1:]); err == nil && args[0] == "atoom-pdf-prepare" {
			_ = os.Chmod(filepath.Dir(cfg.Cache), 0o755) //nolint:gosec // that is the point
		}
		return status
	}
	if calls, ok := hosts[args[0]]; ok {
		if err := without(calls); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "seccomp:", err)
			return wire.ExitSetup
		}
		args = args[1:]
	}
	mode := ""
	var words []string
	if args[0] == "atoom-pdf-child" {
		head := make([]byte, 1024)
		n, _ := syscall.Pread(child.FileFD, head, 0)
		if _, after, ok := bytes.Cut(head[:max(n, 0)], []byte("stand-in:")); ok {
			words = strings.Fields(string(after) + " x")
			mode = words[0]
		}
	}
	if mode == "" {
		status, _ := pdf.RunChild(args)
		return status
	}
	cfg, err := child.Parse(args[1:])
	if err != nil || confine.Confine(cfg.Bounds) != nil {
		return wire.ExitSetup
	}
	ready := func() { _ = wire.Write(os.Stdout, wire.Record{Kind: wire.Ready}) }
	header := func() {
		ready()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Header, A: 1})
	}
	say := func(text string) {
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Page, A: 1, B: uint32(len(text)), Text: []byte(text)}) //nolint:gosec // short
	}
	textEnd := func() { _ = wire.Write(os.Stdout, wire.Record{Kind: wire.TextEnd, A: 1}) }
	notesEnd := func() { _ = wire.Write(os.Stdout, wire.Record{Kind: wire.NotesEnd, A: 1}) }
	marksEnd := func() { _ = wire.Write(os.Stdout, wire.Record{Kind: wire.MarksEnd, A: 1}) }
	end := func() int {
		textEnd()
		notesEnd()
		marksEnd()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.End, A: 1})
		return wire.ExitOK
	}
	// "marks-", and what the child does once the text and the notes are complete, as one that stops while it marks the pages.
	if how, ok := strings.CutPrefix(mode, "marks-"); ok {
		header()
		say("the page")
		textEnd()
		notesEnd()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Mark, A: 1, B: wire.MarkPicture})
		switch how {
		case "trap":
			return wire.ExitTrap
		case "spin":
			time.Sleep(time.Hour)
		case "outside": // a mark of a page that was not read
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Mark, A: 2, B: wire.MarkPicture})
		case "twice":
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Mark, A: 1, B: wire.MarkPictureText})
		}
		return wire.ExitOK
	}
	// "marking-" and "look-", and how a child that still has drawings to look at ends: while it marks the pages, or after the marks,
	// in the look.
	stage, way, staged := strings.Cut(mode, "-")
	if staged && (stage == "marking" || stage == "look") {
		header()
		say("the page")
		textEnd()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.NotesEnd, A: 1, B: wire.ToLook})
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Mark, A: 1, B: wire.MarkPicture})
		if stage == "look" {
			marksEnd()
		}
		switch way {
		case "trap":
			return wire.ExitTrap
		case "spin":
			time.Sleep(time.Hour)
		}
		return 1
	}
	// "draw-", and what a child that draws does wrong. The file has 9 pages to it.
	if how, ok := strings.CutPrefix(mode, "draw-"); ok {
		if len(cfg.Draw) < 2 {
			return wire.ExitSetup
		}
		ready()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Header, A: 9})
		blank := func(page uint32) { _ = wire.Write(os.Stdout, wire.Record{Kind: wire.Blank, A: page}) }
		drawEnd := func(n uint32) int {
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.DrawEnd, A: n})
			return wire.ExitOK
		}
		switch how {
		case "one": // one page, and then the engine stops
			blank(cfg.Draw[0])
			return wire.ExitTrap
		case "other": // a page that was not asked for
			blank(cfg.Draw[1])
			return drawEnd(1)
		case "nothing":
			return drawEnd(0)
		case "picture": // a picture wider than the side
			var out bytes.Buffer
			if png.Encode(&out, image.NewGray(image.Rect(0, 0, int(cfg.Side)+1, 1))) != nil { //nolint:gosec // at most 4096
				return wire.ExitSetup
			}
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Picture, A: cfg.Draw[0], B: uint32(out.Len()), Text: out.Bytes()}) //nolint:gosec // small
			return drawEnd(1)
		case "chunk", "trailing", "sum", "plain": // a PNG with more in it than a picture, or a wrong check sum, or as it should be
			var out bytes.Buffer
			if png.Encode(&out, image.NewGray(image.Rect(0, 0, 2, 2))) != nil {
				return wire.ExitSetup
			}
			data := out.Bytes()
			switch how {
			case "chunk": // a chunk of text between the header and the pixels
				const head = 8 + 25
				text := []byte("\x00\x00\x00\x04tEXta\x00bc")
				text = binary.BigEndian.AppendUint32(text, crc32.ChecksumIEEE(text[4:]))
				data = slices.Concat(data[:head], text, data[head:])
			case "trailing":
				data = append(data, "more"...)
			case "sum":
				data[len(data)-1]++
			}
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Picture, A: cfg.Draw[0], B: uint32(len(data)), Text: data}) //nolint:gosec // small
			blank(cfg.Draw[1])
			return drawEnd(2)
		case "spin":
			time.Sleep(time.Hour)
		}
		return 1
	}
	// "after-", and what the child does once it has sent the text of its page and a note, as one that stops in its reading of the
	// annotations.
	if how, ok := strings.CutPrefix(mode, "after-"); ok {
		header()
		say("the page")
		textEnd()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Note, A: 1, B: 6, Text: []byte("a note")})
		switch how {
		case "trap":
			return wire.ExitTrap
		case "memory":
			return wire.ExitMemory
		case "panic":
			panic("stand-in")
		case "segfault":
			_ = syscall.Kill(os.Getpid(), syscall.SIGSEGV)
			time.Sleep(time.Hour)
		case "spin":
			time.Sleep(time.Hour)
		case "busy":
			for x := 0; ; x++ {
				_ = x
			}
		case "allocate":
			for i := 1; i <= 4096; i++ {
				b := make([]byte, 16<<20)
				for j := 0; j < len(b); j += 4096 {
					b[j] = 1
				}
				sink = append(sink, b)
			}
		case "half":
			return wire.ExitOK
		case "garbage":
			_, _ = io.WriteString(os.Stdout, "this is no record at all")
			return wire.ExitOK
		case "cut":
			// A note that does not arrive whole.
			_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Note, A: 1, B: 100, Text: []byte("half")})
			return wire.ExitTrap
		}
		return 1
	}
	switch mode {
	case "spin":
		// Waits, using no CPU: only the wall time ends it.
		time.Sleep(time.Hour)
	case "busy":
		for x := 0; ; x++ {
			_ = x
		}
	case "allocate":
		header()
		for i := 1; i <= 4096; i++ {
			b := make([]byte, 16<<20)
			for j := 0; j < len(b); j += 4096 {
				b[j] = 1
			}
			sink = append(sink, b)
			_, _ = fmt.Fprintf(os.Stderr, "%d\n", i*16)
		}
		return end()
	case "forever":
		// Writes a page without end.
		header()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Page, A: 1, B: 1<<32 - 1})
		block := []byte(strings.Repeat("endless ", 8<<10))
		for {
			if _, err := os.Stdout.Write(block); err != nil {
				return 1
			}
		}
	case "segfault":
		_ = syscall.Kill(os.Getpid(), syscall.SIGSEGV)
		time.Sleep(time.Hour)
	case "panic":
		panic("stand-in")
	case "exit1":
		return 1
	case "setup":
		return wire.ExitSetup
	case "lie":
		// Says it is ready, and then that it could not be made ready, with words for the log.
		ready()
		_, _ = fmt.Fprintln(os.Stderr, "the secret words of the file")
		return wire.ExitSetup
	case "half":
		header()
		return wire.ExitOK
	case "garbage":
		_, _ = io.WriteString(os.Stdout, "this is no record at all")
		return wire.ExitOK
	case "outside":
		// A page that the file does not have.
		header()
		_ = wire.Write(os.Stdout, wire.Record{Kind: wire.Page, A: 2, B: 1, Text: []byte("x")})
		return end()
	case "environment":
		header()
		say(fmt.Sprintf("variables:%d", len(os.Environ())))
		return end()
	case "look":
		// What a child that is taken over could do, once it has confined itself.
		// The words after the mode: a UNIX socket to connect to, a UDP address to send to and a file to change the mode of.
		if _, err := confine.Lock(cfg.Cache); err != nil || len(words) < 4 {
			return wire.ExitSetup
		}
		header()
		found := []string{"looked"}
		found = append(found, reach(words[1], words[2], words[3])...)
		if f, err := os.Create("/tmp/atoom-pdf-standin-" + fmt.Sprint(os.Getpid())); err == nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			found = append(found, "made-a-file")
		}
		if _, err := os.ReadFile("/etc/hostname"); err == nil {
			found = append(found, "read-a-file")
		}
		if err := exec.Command("/bin/true").Run(); err == nil {
			found = append(found, "ran-a-program")
		}
		if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", os.Getppid())); err == nil {
			found = append(found, "listed-the-driver's-files")
		}
		if err := syscall.Kill(os.Getppid(), 0); err == nil {
			found = append(found, "could-signal-the-driver")
		}
		say(strings.Join(found, " "))
		return end()
	case "linger":
		// Says all it has to say and takes its time to leave, as a child on a loaded machine does.
		header()
		say("lingered")
		code := end()
		time.Sleep(300 * time.Millisecond)
		return code
	case "family":
		// Starts a process of its own that would live on, says its number and waits to be killed.
		header()
		null, err := os.Open(os.DevNull)
		if err != nil {
			return wire.ExitSetup
		}
		sleep := exec.Command("/bin/sleep", "600")
		sleep.Env = []string{}
		sleep.Stdin, sleep.Stdout, sleep.Stderr = null, os.Stdout, null
		if err := sleep.Start(); err != nil {
			return wire.ExitSetup
		}
		say(fmt.Sprint(sleep.Process.Pid))
		return end()
	}
	return 1
}
