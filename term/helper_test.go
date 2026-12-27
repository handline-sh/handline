package term

import (
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The test binary doubles as the program in a session: TestMain runs a
// helper instead of the tests when TERM_TEST_HELPER is set.

func TestMain(m *testing.M) {
	if mode := os.Getenv("TERM_TEST_HELPER"); mode != "" {
		helper(mode)
		os.Exit(0)
	}
	// Reset inherited ignored signals (such as SIGHUP under non-interactive
	// runners) the same way handline term does, except inside the
	// TERM_TEST_SIGNALS subprocess that verifies the pre-reset state.
	if os.Getenv("TERM_TEST_SIGNALS") != "1" {
		catchInheritedSignals()
	}
	os.Exit(m.Run())
}

func rawMode() {
	var t syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, 0, ioctlGetTermios, uintptr(unsafe.Pointer(&t))); e != 0 {
		return
	}
	// cfmakeraw
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB
	t.Cflag |= syscall.CS8
	t.Cc[syscall.VMIN] = 1
	t.Cc[syscall.VTIME] = 0
	syscall.Syscall(syscall.SYS_IOCTL, 0, ioctlSetTermios, uintptr(unsafe.Pointer(&t)))
}

func winsizeOf(fd int) (rows, cols int) {
	var ws winsize
	syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	return int(ws.rows), int(ws.cols)
}

// genOutput is the deterministic output of the "gen" helper: lines of
// ASCII, Chinese and escape sequences.
func genOutput(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	pieces := []string{"hello ", "中文", "檔案 ", "\x1b[1;32m", "\x1b[0m", "\x1b]0;title\x07", "é", "😀", "\t", "abc", "\x1b[?25l", "\x1b[?25h"}
	var b []byte
	line := 0
	for len(b) < n {
		b = append(b, fmt.Sprintf("%06d ", line)...)
		for k := r.Intn(12); k > 0; k-- {
			b = append(b, pieces[r.Intn(len(pieces))]...)
		}
		b = append(b, "\r\n"...)
		line++
	}
	return b
}

func helper(mode string) {
	name, arg, _ := strings.Cut(mode, ":")
	switch name {
	case "fds":
		// Any descriptor leaked across execve cannot have FD_CLOEXEC set;
		// ignore close-on-exec descriptors opened by the child Go runtime
		// itself (such as Linux epoll / race-detector descriptors).
		var open []string
		for fd := 0; fd < 256; fd++ {
			flags, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
			if e == 0 && flags&syscall.FD_CLOEXEC == 0 {
				open = append(open, strconv.Itoa(fd))
			}
		}
		fmt.Printf("FDS %s\r\n", strings.Join(open, " "))
		time.Sleep(200 * time.Millisecond)
	case "sigs":
		fmt.Printf("SIGS INT=%v HUP=%v QUIT=%v\r\n", signal.Ignored(syscall.SIGINT), signal.Ignored(syscall.SIGHUP), signal.Ignored(syscall.SIGQUIT))
		time.Sleep(200 * time.Millisecond)
	case "env":
		env := os.Environ()
		sort.Strings(env)
		fmt.Printf("ENV %s ENDENV\r\n", strings.Join(env, "\x1f"))
		time.Sleep(200 * time.Millisecond)
	case "gen":
		// gen:SEED:BYTES writes genOutput unchanged, then waits.
		seedS, nS, _ := strings.Cut(arg, ":")
		seed, _ := strconv.ParseInt(seedS, 10, 64)
		n, _ := strconv.Atoi(nS)
		rawMode()
		out := genOutput(seed, n)
		for len(out) > 0 {
			k := min(len(out), 1000+rand.Intn(5000))
			os.Stdout.Write(out[:k])
			out = out[k:]
		}
		if os.Getenv("TERM_TEST_EXIT") == "1" {
			time.Sleep(100 * time.Millisecond)
			return
		}
		time.Sleep(time.Hour)
	case "record":
		// record:FILE appends every input byte to FILE.
		rawMode()
		f, err := os.OpenFile(arg, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			os.Exit(3)
		}
		os.Stdout.WriteString("READY\r\n")
		buf := make([]byte, 64<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				f.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	case "noread":
		// Raw mode, never reads; a heartbeat on the output.
		rawMode()
		os.Stdout.WriteString("READY\r\n")
		for i := 0; ; i++ {
			fmt.Printf("beat %d\r\n", i)
			time.Sleep(50 * time.Millisecond)
		}
	case "winch":
		// Reports the size at start and after every SIGWINCH.
		rawMode()
		ch := make(chan os.Signal, 16)
		signal.Notify(ch, syscall.SIGWINCH)
		r, c := winsizeOf(0)
		fmt.Printf("SIZE %d %d\r\n", r, c)
		for range ch {
			r, c := winsizeOf(0)
			fmt.Printf("WINCH %d %d\r\n", r, c)
		}
	case "alt":
		// alt:BYTES sets full-screen modes, then writes BYTES of filler
		// and reports SIGWINCH.
		n, _ := strconv.Atoi(arg)
		rawMode()
		ch := make(chan os.Signal, 16)
		signal.Notify(ch, syscall.SIGWINCH)
		os.Stdout.WriteString("\x1b[?1049h\x1b[?1h\x1b=\x1b[?2004h\x1b[?1002h\x1b[?1006h\x1b[?25l")
		line := strings.Repeat("x", 99) + "\n"
		for i := 0; i < n/100; i++ {
			os.Stdout.WriteString(line)
		}
		os.Stdout.WriteString("FILLED\r\n")
		for range ch {
			r, c := winsizeOf(0)
			fmt.Printf("WINCH %d %d\r\n", r, c)
		}
	case "exit":
		code, _ := strconv.Atoi(arg)
		os.Exit(code)
	}
}
